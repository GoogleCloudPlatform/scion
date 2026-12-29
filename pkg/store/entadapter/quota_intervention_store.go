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

package entadapter

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/quotaintervention"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxQuotaInterventionCASRetries = 16

func quotaInterventionActionRank(action string) int {
	switch action {
	case store.TokenActionStopAndPause:
		return 2
	case store.TokenActionSuspendAndPause:
		return 1
	default:
		return 0
	}
}

func entQuotaInterventionToStore(row *ent.QuotaIntervention) *store.QuotaIntervention {
	if row == nil {
		return nil
	}
	var leaseUntil *time.Time
	if row.LeaseUntil != nil {
		t := row.LeaseUntil.UTC().Truncate(time.Microsecond)
		leaseUntil = &t
	}
	var noticeSentAt *time.Time
	if row.NoticeSentAt != nil {
		t := row.NoticeSentAt.UTC().Truncate(time.Microsecond)
		noticeSentAt = &t
	}
	var terminalAt *time.Time
	if row.TerminalAt != nil {
		t := row.TerminalAt.UTC().Truncate(time.Microsecond)
		terminalAt = &t
	}
	refs := make([]store.QuotaInterventionRuleRef, len(row.RuleRefs))
	for i, r := range row.RuleRefs {
		r.WindowStartUTC = r.WindowStartUTC.UTC().Truncate(time.Microsecond)
		refs[i] = r
	}
	return &store.QuotaIntervention{
		ID:            row.ID.String(),
		AgentID:       row.AgentID,
		RunID:         row.RunID,
		Generation:    row.Generation,
		Revision:      row.Revision,
		Action:        row.Action,
		Status:        row.Status,
		DueAt:         row.DueAt.UTC().Truncate(time.Microsecond),
		LeaseOwner:    row.LeaseOwner,
		LeaseUntil:    leaseUntil,
		AttemptCount:  row.AttemptCount,
		RuleRefs:      refs,
		NoticedAction: row.NoticedAction,
		NoticeSentAt:  noticeSentAt,
		Reason:        row.Reason,
		LastError:     row.LastError,
		TerminalAt:    terminalAt,
		CreatedAt:     row.CreatedAt.UTC().Truncate(time.Microsecond),
		UpdatedAt:     row.UpdatedAt.UTC().Truncate(time.Microsecond),
	}
}

type ruleRefKey struct {
	limitDefID     string
	scopeKind      string
	scopeID        string
	projectScopeID string
	windowStart    int64
	action         string
}

func logicalRuleRefKey(r store.QuotaInterventionRuleRef) ruleRefKey {
	return ruleRefKey{
		limitDefID:     r.LimitDefID,
		scopeKind:      r.ScopeKind,
		scopeID:        r.ScopeID,
		projectScopeID: r.ProjectScopeID,
		windowStart:    r.WindowStartUTC.UTC().Truncate(time.Microsecond).UnixMicro(),
		action:         r.Action,
	}
}

func ruleRefsLogicalEqual(a, b []store.QuotaInterventionRuleRef) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	seen := make(map[ruleRefKey]struct{}, len(a))
	for _, r := range a {
		seen[logicalRuleRefKey(r)] = struct{}{}
	}
	for _, r := range b {
		if _, ok := seen[logicalRuleRefKey(r)]; !ok {
			return false
		}
	}
	return true
}

func mergeQuotaInterventionRuleRefs(existing, incoming []store.QuotaInterventionRuleRef) []store.QuotaInterventionRuleRef {
	seen := make(map[ruleRefKey]struct{}, len(existing)+len(incoming))
	out := make([]store.QuotaInterventionRuleRef, 0, len(existing)+len(incoming))
	add := func(r store.QuotaInterventionRuleRef) {
		r.WindowStartUTC = r.WindowStartUTC.UTC().Truncate(time.Microsecond)
		k := logicalRuleRefKey(r)
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, r)
	}
	for _, r := range existing {
		add(r)
	}
	for _, r := range incoming {
		add(r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LimitName != out[j].LimitName {
			return out[i].LimitName < out[j].LimitName
		}
		if out[i].ScopeKind != out[j].ScopeKind {
			return out[i].ScopeKind < out[j].ScopeKind
		}
		if out[i].ScopeID != out[j].ScopeID {
			return out[i].ScopeID < out[j].ScopeID
		}
		if out[i].ProjectScopeID != out[j].ProjectScopeID {
			return out[i].ProjectScopeID < out[j].ProjectScopeID
		}
		if !out[i].WindowStartUTC.Equal(out[j].WindowStartUTC) {
			return out[i].WindowStartUTC.Before(out[j].WindowStartUTC)
		}
		if out[i].Action != out[j].Action {
			return out[i].Action < out[j].Action
		}
		return out[i].LimitDefID < out[j].LimitDefID
	})
	return out
}

// UpsertQuotaIntervention implements store.UsageBudgetStore.UpsertQuotaIntervention.
func (s *UsageLedgerStore) UpsertQuotaIntervention(ctx context.Context, req store.QuotaInterventionUpsertRequest) (*store.QuotaInterventionUpsertResult, error) {
	if req.AgentID == "" || req.RunID == "" {
		return nil, fmt.Errorf("%w: agent_id and run_id are required", store.ErrInvalidInput)
	}
	if quotaInterventionActionRank(req.Action) == 0 {
		return nil, fmt.Errorf("%w: unsupported intervention action %q", store.ErrInvalidInput, req.Action)
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	dueAt := req.DueAt
	if dueAt.IsZero() {
		dueAt = now
	}
	dueAt = dueAt.UTC().Truncate(time.Microsecond)

	for attempt := 0; attempt < maxQuotaInterventionCASRetries; attempt++ {
		existing, err := s.client.QuotaIntervention.Query().
			Where(
				quotaintervention.AgentIDEQ(req.AgentID),
				quotaintervention.RunIDEQ(req.RunID),
				quotaintervention.GenerationEQ(req.Generation),
			).
			Only(ctx)
		if err != nil {
			if !ent.IsNotFound(err) {
				return nil, mapError(err)
			}
			refs := mergeQuotaInterventionRuleRefs(nil, req.RuleRefs)
			created, cErr := s.client.QuotaIntervention.Create().
				SetID(uuid.New()).
				SetAgentID(req.AgentID).
				SetRunID(req.RunID).
				SetGeneration(req.Generation).
				SetRevision(1).
				SetAction(req.Action).
				SetStatus(store.QuotaInterventionStatusPending).
				SetDueAt(dueAt).
				SetLeaseOwner("").
				SetAttemptCount(0).
				SetRuleRefs(refs).
				SetNoticedAction("").
				SetReason("").
				SetLastError("").
				SetCreatedAt(now).
				SetUpdatedAt(now).
				Save(ctx)
			if cErr != nil {
				if ent.IsConstraintError(cErr) {
					continue
				}
				return nil, mapError(cErr)
			}
			return &store.QuotaInterventionUpsertResult{
				Intervention: entQuotaInterventionToStore(created),
				Created:      true,
				NeedsNotice:  true,
			}, nil
		}

		switch existing.Status {
		case store.QuotaInterventionStatusSucceeded:
			return &store.QuotaInterventionUpsertResult{
				Intervention: entQuotaInterventionToStore(existing),
				Suppressed:   true,
			}, nil

		case store.QuotaInterventionStatusSkipped, store.QuotaInterventionStatusFailed:
			if quotaInterventionActionRank(req.Action) <= quotaInterventionActionRank(existing.Action) {
				return &store.QuotaInterventionUpsertResult{
					Intervention: entQuotaInterventionToStore(existing),
					Suppressed:   true,
				}, nil
			}
			merged := mergeQuotaInterventionRuleRefs(existing.RuleRefs, req.RuleRefs)
			n, uErr := s.client.QuotaIntervention.Update().
				Where(
					quotaintervention.IDEQ(existing.ID),
					quotaintervention.RevisionEQ(existing.Revision),
				).
				SetAction(req.Action).
				SetStatus(store.QuotaInterventionStatusPending).
				SetDueAt(dueAt).
				SetLeaseOwner("").
				ClearLeaseUntil().
				SetAttemptCount(0).
				SetRuleRefs(merged).
				SetNoticedAction("").
				ClearNoticeSentAt().
				SetReason("").
				SetLastError("").
				ClearTerminalAt().
				SetRevision(existing.Revision + 1).
				SetUpdatedAt(now).
				Save(ctx)
			if uErr != nil {
				return nil, mapError(uErr)
			}
			if n == 0 {
				continue
			}
			reloaded, rErr := s.client.QuotaIntervention.Get(ctx, existing.ID)
			if rErr != nil {
				return nil, mapError(rErr)
			}
			return &store.QuotaInterventionUpsertResult{
				Intervention: entQuotaInterventionToStore(reloaded),
				Reopened:     true,
				Upgraded:     true,
				NeedsNotice:  true,
			}, nil

		case store.QuotaInterventionStatusCancelled:
			refs := mergeQuotaInterventionRuleRefs(nil, req.RuleRefs)
			n, uErr := s.client.QuotaIntervention.Update().
				Where(
					quotaintervention.IDEQ(existing.ID),
					quotaintervention.RevisionEQ(existing.Revision),
				).
				SetAction(req.Action).
				SetStatus(store.QuotaInterventionStatusPending).
				SetDueAt(dueAt).
				SetLeaseOwner("").
				ClearLeaseUntil().
				SetAttemptCount(0).
				SetRuleRefs(refs).
				SetNoticedAction("").
				ClearNoticeSentAt().
				SetReason("").
				SetLastError("").
				ClearTerminalAt().
				SetRevision(existing.Revision + 1).
				SetUpdatedAt(now).
				Save(ctx)
			if uErr != nil {
				return nil, mapError(uErr)
			}
			if n == 0 {
				continue
			}
			reloaded, rErr := s.client.QuotaIntervention.Get(ctx, existing.ID)
			if rErr != nil {
				return nil, mapError(rErr)
			}
			return &store.QuotaInterventionUpsertResult{
				Intervention: entQuotaInterventionToStore(reloaded),
				Reopened:     true,
				NeedsNotice:  true,
			}, nil

		case store.QuotaInterventionStatusPending:
			merged := mergeQuotaInterventionRuleRefs(existing.RuleRefs, req.RuleRefs)
			upgraded := quotaInterventionActionRank(req.Action) > quotaInterventionActionRank(existing.Action)
			if !upgraded && ruleRefsLogicalEqual(existing.RuleRefs, merged) {
				stRow := entQuotaInterventionToStore(existing)
				return &store.QuotaInterventionUpsertResult{
					Intervention: stRow,
					Upgraded:     false,
					NeedsNotice:  stRow.NoticedAction != stRow.Action,
				}, nil
			}
			upd := s.client.QuotaIntervention.Update().
				Where(
					quotaintervention.IDEQ(existing.ID),
					quotaintervention.RevisionEQ(existing.Revision),
				).
				SetRuleRefs(merged).
				SetRevision(existing.Revision + 1).
				SetUpdatedAt(now)
			if upgraded {
				nextDue := existing.DueAt.UTC().Truncate(time.Microsecond)
				if dueAt.After(nextDue) {
					nextDue = dueAt
				}
				upd = upd.
					SetAction(req.Action).
					SetDueAt(nextDue).
					SetAttemptCount(0).
					SetNoticedAction("").
					ClearNoticeSentAt().
					SetLeaseOwner("").
					ClearLeaseUntil()
			}
			n, uErr := upd.Save(ctx)
			if uErr != nil {
				return nil, mapError(uErr)
			}
			if n == 0 {
				continue
			}
			reloaded, rErr := s.client.QuotaIntervention.Get(ctx, existing.ID)
			if rErr != nil {
				return nil, mapError(rErr)
			}
			stRow := entQuotaInterventionToStore(reloaded)
			return &store.QuotaInterventionUpsertResult{
				Intervention: stRow,
				Upgraded:     upgraded,
				NeedsNotice:  upgraded || stRow.NoticedAction != stRow.Action,
			}, nil

		default:
			return &store.QuotaInterventionUpsertResult{
				Intervention: entQuotaInterventionToStore(existing),
				Suppressed:   true,
			}, nil
		}
	}

	return nil, store.ErrVersionConflict
}

// RecordSkippedQuotaIntervention implements store.UsageBudgetStore.RecordSkippedQuotaIntervention.
func (s *UsageLedgerStore) RecordSkippedQuotaIntervention(ctx context.Context, req store.QuotaInterventionUpsertRequest, reason string) (*store.QuotaIntervention, error) {
	if req.AgentID == "" || req.RunID == "" {
		return nil, fmt.Errorf("%w: agent_id and run_id are required", store.ErrInvalidInput)
	}
	if quotaInterventionActionRank(req.Action) == 0 {
		return nil, fmt.Errorf("%w: unsupported intervention action %q", store.ErrInvalidInput, req.Action)
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)

	for attempt := 0; attempt < maxQuotaInterventionCASRetries; attempt++ {
		existing, err := s.client.QuotaIntervention.Query().
			Where(
				quotaintervention.AgentIDEQ(req.AgentID),
				quotaintervention.RunIDEQ(req.RunID),
				quotaintervention.GenerationEQ(req.Generation),
			).
			Only(ctx)
		if err != nil {
			if !ent.IsNotFound(err) {
				return nil, mapError(err)
			}
			refs := mergeQuotaInterventionRuleRefs(nil, req.RuleRefs)
			created, cErr := s.client.QuotaIntervention.Create().
				SetID(uuid.New()).
				SetAgentID(req.AgentID).
				SetRunID(req.RunID).
				SetGeneration(req.Generation).
				SetRevision(1).
				SetAction(req.Action).
				SetStatus(store.QuotaInterventionStatusSkipped).
				SetDueAt(now).
				SetLeaseOwner("").
				SetAttemptCount(0).
				SetRuleRefs(refs).
				SetNoticedAction("").
				SetReason(reason).
				SetLastError("").
				SetTerminalAt(now).
				SetCreatedAt(now).
				SetUpdatedAt(now).
				Save(ctx)
			if cErr != nil {
				if ent.IsConstraintError(cErr) {
					continue
				}
				return nil, mapError(cErr)
			}
			return entQuotaInterventionToStore(created), nil
		}

		// Preserve terminal succeeded rows or any existing row with a stronger action.
		if existing.Status == store.QuotaInterventionStatusSucceeded ||
			quotaInterventionActionRank(existing.Action) > quotaInterventionActionRank(req.Action) {
			return entQuotaInterventionToStore(existing), nil
		}
		if existing.Status == store.QuotaInterventionStatusSkipped && existing.Action == req.Action {
			return entQuotaInterventionToStore(existing), nil
		}

		merged := mergeQuotaInterventionRuleRefs(existing.RuleRefs, req.RuleRefs)
		n, uErr := s.client.QuotaIntervention.Update().
			Where(
				quotaintervention.IDEQ(existing.ID),
				quotaintervention.RevisionEQ(existing.Revision),
			).
			SetAction(req.Action).
			SetStatus(store.QuotaInterventionStatusSkipped).
			SetDueAt(now).
			SetLeaseOwner("").
			ClearLeaseUntil().
			SetRuleRefs(merged).
			SetReason(reason).
			SetLastError("").
			SetTerminalAt(now).
			SetRevision(existing.Revision + 1).
			SetUpdatedAt(now).
			Save(ctx)
		if uErr != nil {
			return nil, mapError(uErr)
		}
		if n == 0 {
			continue
		}
		reloaded, rErr := s.client.QuotaIntervention.Get(ctx, existing.ID)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		return entQuotaInterventionToStore(reloaded), nil
	}

	return nil, store.ErrVersionConflict
}

// GetQuotaIntervention implements store.UsageBudgetStore.GetQuotaIntervention.
func (s *UsageLedgerStore) GetQuotaIntervention(ctx context.Context, id string) (*store.QuotaIntervention, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	row, err := s.client.QuotaIntervention.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entQuotaInterventionToStore(row), nil
}

// ListQuotaInterventionsByAgent implements store.UsageBudgetStore.ListQuotaInterventionsByAgent.
func (s *UsageLedgerStore) ListQuotaInterventionsByAgent(ctx context.Context, agentID string, limit int) ([]*store.QuotaIntervention, error) {
	if agentID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.client.QuotaIntervention.Query().
		Where(quotaintervention.AgentIDEQ(agentID)).
		Order(
			ent.Desc(quotaintervention.FieldUpdatedAt),
			ent.Desc(quotaintervention.FieldID),
		).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.QuotaIntervention, 0, len(rows))
	for _, r := range rows {
		out = append(out, entQuotaInterventionToStore(r))
	}
	return out, nil
}

// MarkQuotaInterventionNoticed implements store.UsageBudgetStore.MarkQuotaInterventionNoticed.
func (s *UsageLedgerStore) MarkQuotaInterventionNoticed(ctx context.Context, id string, expectedRevision int64, action string, sentAt, dueAt time.Time) (*store.QuotaIntervention, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	if sentAt.IsZero() {
		sentAt = time.Now()
	}
	sentAt = sentAt.UTC().Truncate(time.Microsecond)
	if dueAt.IsZero() {
		dueAt = sentAt
	}
	dueAt = dueAt.UTC().Truncate(time.Microsecond)

	existing, err := s.client.QuotaIntervention.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	if existing.Revision != expectedRevision || existing.Status != store.QuotaInterventionStatusPending {
		return nil, store.ErrVersionConflict
	}
	nextDue := existing.DueAt.UTC().Truncate(time.Microsecond)
	if dueAt.After(nextDue) {
		nextDue = dueAt
	}

	n, err := s.client.QuotaIntervention.Update().
		Where(
			quotaintervention.IDEQ(uid),
			quotaintervention.RevisionEQ(expectedRevision),
			quotaintervention.StatusEQ(store.QuotaInterventionStatusPending),
		).
		SetAction(action).
		SetNoticedAction(action).
		SetNoticeSentAt(sentAt).
		SetDueAt(nextDue).
		SetLeaseOwner("").
		ClearLeaseUntil().
		SetRevision(expectedRevision + 1).
		SetUpdatedAt(sentAt).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrVersionConflict
	}
	row, err := s.client.QuotaIntervention.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entQuotaInterventionToStore(row), nil
}

// ClaimDueQuotaInterventions implements store.UsageBudgetStore.ClaimDueQuotaInterventions.
func (s *UsageLedgerStore) ClaimDueQuotaInterventions(ctx context.Context, now time.Time, leaseOwner string, leaseDuration time.Duration, limit int) ([]*store.QuotaIntervention, error) {
	if leaseOwner == "" {
		return nil, fmt.Errorf("%w: lease_owner is required", store.ErrInvalidInput)
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	if leaseDuration <= 0 {
		leaseDuration = 60 * time.Second
	}
	leaseUntil := now.Add(leaseDuration).UTC().Truncate(time.Microsecond)
	if limit <= 0 {
		limit = 10
	}

	candidates, err := s.client.QuotaIntervention.Query().
		Where(
			quotaintervention.StatusEQ(store.QuotaInterventionStatusPending),
			quotaintervention.DueAtLTE(now),
			quotaintervention.Or(
				quotaintervention.LeaseUntilIsNil(),
				quotaintervention.LeaseUntilLTE(now),
			),
		).
		Order(
			ent.Asc(quotaintervention.FieldDueAt),
			ent.Asc(quotaintervention.FieldID),
		).
		Limit(limit * 3).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	claimed := make([]*store.QuotaIntervention, 0, len(candidates))
	for _, cand := range candidates {
		if len(claimed) >= limit {
			break
		}
		n, uErr := s.client.QuotaIntervention.Update().
			Where(
				quotaintervention.IDEQ(cand.ID),
				quotaintervention.RevisionEQ(cand.Revision),
				quotaintervention.StatusEQ(store.QuotaInterventionStatusPending),
				quotaintervention.DueAtLTE(now),
				quotaintervention.Or(
					quotaintervention.LeaseUntilIsNil(),
					quotaintervention.LeaseUntilLTE(now),
				),
			).
			SetLeaseOwner(leaseOwner).
			SetLeaseUntil(leaseUntil).
			SetAttemptCount(cand.AttemptCount + 1).
			SetRevision(cand.Revision + 1).
			SetUpdatedAt(now).
			Save(ctx)
		if uErr != nil {
			return nil, mapError(uErr)
		}
		if n == 0 {
			// Another replica claimed or updated this row first.
			continue
		}
		reloaded, rErr := s.client.QuotaIntervention.Get(ctx, cand.ID)
		if rErr != nil {
			return nil, mapError(rErr)
		}
		claimed = append(claimed, entQuotaInterventionToStore(reloaded))
	}
	return claimed, nil
}

// FinalizeQuotaIntervention implements store.UsageBudgetStore.FinalizeQuotaIntervention.
func (s *UsageLedgerStore) FinalizeQuotaIntervention(ctx context.Context, id, leaseOwner string, expectedRevision int64, status, reason, lastError string, terminalAt time.Time) (*store.QuotaIntervention, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	if terminalAt.IsZero() {
		terminalAt = time.Now()
	}
	terminalAt = terminalAt.UTC().Truncate(time.Microsecond)
	n, err := s.client.QuotaIntervention.Update().
		Where(
			quotaintervention.IDEQ(uid),
			quotaintervention.LeaseOwnerEQ(leaseOwner),
			quotaintervention.RevisionEQ(expectedRevision),
			quotaintervention.StatusEQ(store.QuotaInterventionStatusPending),
		).
		SetStatus(status).
		SetReason(reason).
		SetLastError(lastError).
		SetTerminalAt(terminalAt).
		SetLeaseOwner("").
		ClearLeaseUntil().
		SetRevision(expectedRevision + 1).
		SetUpdatedAt(terminalAt).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrVersionConflict
	}
	row, err := s.client.QuotaIntervention.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entQuotaInterventionToStore(row), nil
}

// RescheduleQuotaIntervention implements store.UsageBudgetStore.RescheduleQuotaIntervention.
func (s *UsageLedgerStore) RescheduleQuotaIntervention(ctx context.Context, id, leaseOwner string, expectedRevision int64, nextDueAt time.Time, lastError string, now time.Time) (*store.QuotaIntervention, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, store.ErrNotFound
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC().Truncate(time.Microsecond)
	nextDueAt = nextDueAt.UTC().Truncate(time.Microsecond)
	n, err := s.client.QuotaIntervention.Update().
		Where(
			quotaintervention.IDEQ(uid),
			quotaintervention.LeaseOwnerEQ(leaseOwner),
			quotaintervention.RevisionEQ(expectedRevision),
			quotaintervention.StatusEQ(store.QuotaInterventionStatusPending),
		).
		SetDueAt(nextDueAt).
		SetLeaseOwner("").
		ClearLeaseUntil().
		SetLastError(lastError).
		SetRevision(expectedRevision + 1).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if n == 0 {
		return nil, store.ErrVersionConflict
	}
	row, err := s.client.QuotaIntervention.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entQuotaInterventionToStore(row), nil
}

// SweepQuotaInterventions implements store.UsageBudgetStore.SweepQuotaInterventions.
func (s *UsageLedgerStore) SweepQuotaInterventions(ctx context.Context, cutoffUTC time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 500
	}
	cutoffUTC = cutoffUTC.UTC().Truncate(time.Microsecond)
	ids, err := s.client.QuotaIntervention.Query().
		Where(
			quotaintervention.StatusNEQ(store.QuotaInterventionStatusPending),
			quotaintervention.TerminalAtNotNil(),
			quotaintervention.TerminalAtLT(cutoffUTC),
		).
		Limit(limit).
		IDs(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	deleted, err := s.client.QuotaIntervention.Delete().
		Where(quotaintervention.IDIn(ids...)).
		Exec(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return int64(deleted), nil
}
