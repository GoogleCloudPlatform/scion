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
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/ruleproposal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var _ store.RuleProposalStore = (*CompositeStore)(nil)
var _ store.RuleProposalStore = (*RuleProposalStore)(nil)

// RuleProposalStore implements store.RuleProposalStore using Ent ORM.
type RuleProposalStore struct {
	client *ent.Client
	inTx   bool
}

// NewRuleProposalStore creates a new Ent-backed RuleProposalStore.
func NewRuleProposalStore(client *ent.Client) *RuleProposalStore {
	return &RuleProposalStore{client: client}
}

func entRuleProposalToStore(row *ent.RuleProposal) *store.RuleProposal {
	out := &store.RuleProposal{
		ID:                    row.ID.String(),
		ProjectID:             row.ProjectID.String(),
		Consumer:              row.Consumer,
		Verb:                  string(row.Verb),
		Content:               row.Content,
		ContentDigest:         row.ContentDigest,
		ProposerPrincipalKind: row.ProposerPrincipalKind,
		ProposerPrincipalID:   row.ProposerPrincipalID,
		Status:                string(row.Status),
		CreatedAt:             row.CreatedAt.UTC(),
		UpdatedAt:             row.UpdatedAt.UTC(),
		ExpiresAt:             row.ExpiresAt.UTC(),
	}
	if row.TargetID != nil {
		s := row.TargetID.String()
		out.TargetID = &s
	}
	if row.BaseRevision != nil {
		rev := *row.BaseRevision
		out.BaseRevision = &rev
	}
	if row.ApproverPrincipalKind != nil {
		s := *row.ApproverPrincipalKind
		out.ApproverPrincipalKind = &s
	}
	if row.ApproverPrincipalID != nil {
		s := *row.ApproverPrincipalID
		out.ApproverPrincipalID = &s
	}
	if row.DecisionRef != nil {
		s := *row.DecisionRef
		out.DecisionRef = &s
	}
	if row.DecidedAt != nil {
		ts := row.DecidedAt.UTC()
		out.DecidedAt = &ts
	}
	return out
}

// validateRuleProposalConsumer is the single store-level validation site for
// rule proposal consumer identifiers (ptone/scion#10464).
func validateRuleProposalConsumer(consumer string) error {
	if !store.IsValidRuleProposalConsumer(consumer) {
		return fmt.Errorf("%w: unknown rule proposal consumer %q", store.ErrInvalidInput, consumer)
	}
	return nil
}

// CreateRuleProposal persists a new consumer-neutral rule proposal in status
// "pending". Enforces:
//   - registered consumer (validateRuleProposalConsumer)
//   - valid verb and strict target/base-revision pairing:
//     verb == "create" <=> target_id == nil && base_revision == nil
//   - valid UTF-8 JSON content within MaxRuleProposalContentBytes
//   - deterministic sha256 content digest over verbatim content bytes
//   - non-empty proposer identity and expires_at > created_at
func (s *RuleProposalStore) CreateRuleProposal(ctx context.Context, proposal *store.RuleProposal) error {
	if proposal == nil {
		return fmt.Errorf("%w: rule proposal is nil", store.ErrInvalidInput)
	}
	if err := validateRuleProposalConsumer(proposal.Consumer); err != nil {
		return err
	}
	projectUUID, err := parseUUID(proposal.ProjectID)
	if err != nil {
		return err
	}
	if projectUUID == uuid.Nil {
		return fmt.Errorf("%w: project_id must not be nil UUID", store.ErrInvalidInput)
	}
	if !store.IsValidRuleProposalVerb(proposal.Verb) {
		return fmt.Errorf("%w: invalid rule proposal verb %q", store.ErrInvalidInput, proposal.Verb)
	}

	// Enforce strict invariant:
	//   verb == "create" <=> target_id == nil && base_revision == nil
	// Non-create verbs require both target_id (non-nil UUID) and
	// base_revision >= 1 (a stored 0 can never be verified at approval).
	var targetUUID *uuid.UUID
	var baseRev *int64
	if proposal.Verb == store.RuleProposalVerbCreate {
		if proposal.TargetID != nil && *proposal.TargetID != "" {
			return fmt.Errorf("%w: create proposal must not set target_id", store.ErrInvalidInput)
		}
		if proposal.BaseRevision != nil {
			return fmt.Errorf("%w: create proposal must not set base_revision", store.ErrInvalidInput)
		}
	} else {
		if proposal.TargetID == nil || *proposal.TargetID == "" {
			return fmt.Errorf("%w: %s proposal requires target_id", store.ErrInvalidInput, proposal.Verb)
		}
		parsedTarget, err := parseUUID(*proposal.TargetID)
		if err != nil {
			return err
		}
		if parsedTarget == uuid.Nil {
			return fmt.Errorf("%w: target_id must not be nil UUID", store.ErrInvalidInput)
		}
		targetUUID = &parsedTarget

		if proposal.BaseRevision == nil {
			return fmt.Errorf("%w: %s proposal requires base_revision", store.ErrInvalidInput, proposal.Verb)
		}
		rev := *proposal.BaseRevision
		if rev < 1 {
			return fmt.Errorf("%w: %s proposal requires base_revision >= 1 (got %d)", store.ErrInvalidInput, proposal.Verb, rev)
		}
		baseRev = &rev
	}

	if proposal.Content == "" {
		return fmt.Errorf("%w: content is required", store.ErrInvalidInput)
	}
	if len(proposal.Content) > store.MaxRuleProposalContentBytes {
		return fmt.Errorf("%w: content exceeds %d bytes", store.ErrInvalidInput, store.MaxRuleProposalContentBytes)
	}
	if !utf8.ValidString(proposal.Content) {
		return fmt.Errorf("%w: content must be valid UTF-8", store.ErrInvalidInput)
	}
	trimmedContent := strings.TrimSpace(proposal.Content)
	if len(trimmedContent) == 0 || trimmedContent[0] != '{' || !json.Valid([]byte(proposal.Content)) {
		return fmt.Errorf("%w: content must be a valid JSON object", store.ErrInvalidInput)
	}

	computedDigest := store.ComputeRuleProposalDigest([]byte(proposal.Content))
	if proposal.ContentDigest != "" && proposal.ContentDigest != computedDigest {
		return fmt.Errorf("%w: content_digest does not match content", store.ErrInvalidInput)
	}

	if strings.TrimSpace(proposal.ProposerPrincipalKind) == "" {
		return fmt.Errorf("%w: proposer_principal_kind is required", store.ErrInvalidInput)
	}
	if len(proposal.ProposerPrincipalKind) > 32 {
		return fmt.Errorf("%w: proposer_principal_kind exceeds 32 chars", store.ErrInvalidInput)
	}
	if strings.TrimSpace(proposal.ProposerPrincipalID) == "" {
		return fmt.Errorf("%w: proposer_principal_id is required", store.ErrInvalidInput)
	}
	if len(proposal.ProposerPrincipalID) > 128 {
		return fmt.Errorf("%w: proposer_principal_id exceeds 128 chars", store.ErrInvalidInput)
	}

	if proposal.Status != "" && proposal.Status != store.RuleProposalStatusPending {
		return fmt.Errorf("%w: new rule proposal must have status %q (got %q)", store.ErrInvalidInput, store.RuleProposalStatusPending, proposal.Status)
	}

	var uid uuid.UUID
	if proposal.ID != "" {
		uid, err = parseUUID(proposal.ID)
		if err != nil {
			return err
		}
		if uid == uuid.Nil {
			return fmt.Errorf("%w: id must not be nil UUID", store.ErrInvalidInput)
		}
	} else {
		uid = uuid.New()
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	createdAt := now
	if !proposal.CreatedAt.IsZero() {
		createdAt = proposal.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	if proposal.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: expires_at is required", store.ErrInvalidInput)
	}
	expiresAt := proposal.ExpiresAt.UTC().Truncate(time.Microsecond)
	if !expiresAt.After(createdAt) {
		return fmt.Errorf("%w: expires_at must be after created_at", store.ErrInvalidInput)
	}

	create := s.client.RuleProposal.Create().
		SetID(uid).
		SetProjectID(projectUUID).
		SetConsumer(proposal.Consumer).
		SetNillableTargetID(targetUUID).
		SetNillableBaseRevision(baseRev).
		SetVerb(ruleproposal.Verb(proposal.Verb)).
		SetContent(proposal.Content).
		SetContentDigest(computedDigest).
		SetProposerPrincipalKind(proposal.ProposerPrincipalKind).
		SetProposerPrincipalID(proposal.ProposerPrincipalID).
		SetStatus(ruleproposal.StatusPending).
		SetCreatedAt(createdAt).
		SetUpdatedAt(createdAt).
		SetExpiresAt(expiresAt)

	if proposal.DecisionRef != nil && *proposal.DecisionRef != "" {
		if len(*proposal.DecisionRef) > 256 {
			return fmt.Errorf("%w: decision_ref exceeds 256 chars", store.ErrInvalidInput)
		}
		create.SetDecisionRef(*proposal.DecisionRef)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}

	*proposal = *entRuleProposalToStore(created)
	return nil
}

// GetRuleProposal retrieves a rule proposal by UUID.
func (s *RuleProposalStore) GetRuleProposal(ctx context.Context, id string) (*store.RuleProposal, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	row, err := s.client.RuleProposal.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entRuleProposalToStore(row), nil
}

// ListRuleProposals lists proposals matching filter, ordered newest-first
// (created_at DESC, id DESC), with keyset pagination via opts.Cursor.
func (s *RuleProposalStore) ListRuleProposals(
	ctx context.Context,
	filter store.RuleProposalFilter,
	opts store.ListOptions,
) (*store.ListResult[store.RuleProposal], error) {
	q := s.client.RuleProposal.Query()
	if filter.ProjectID != "" {
		projectUUID, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		q = q.Where(ruleproposal.ProjectIDEQ(projectUUID))
	}
	if filter.Consumer != "" {
		if err := validateRuleProposalConsumer(filter.Consumer); err != nil {
			return nil, err
		}
		q = q.Where(ruleproposal.ConsumerEQ(filter.Consumer))
	}
	if filter.Status != "" {
		if !store.IsValidRuleProposalStatus(filter.Status) {
			return nil, fmt.Errorf("%w: invalid rule proposal status %q", store.ErrInvalidInput, filter.Status)
		}
		q = q.Where(ruleproposal.StatusEQ(ruleproposal.Status(filter.Status)))
	}
	if filter.ProposerPrincipalID != "" {
		q = q.Where(ruleproposal.ProposerPrincipalIDEQ(filter.ProposerPrincipalID))
	}
	if filter.TargetID != "" {
		targetUUID, err := parseUUID(filter.TargetID)
		if err != nil {
			return nil, err
		}
		q = q.Where(ruleproposal.TargetIDEQ(targetUUID))
	}
	if filter.DecisionRef != "" {
		q = q.Where(ruleproposal.DecisionRefEQ(filter.DecisionRef))
	}
	if filter.ExpiresBefore != nil {
		q = q.Where(ruleproposal.ExpiresAtLTE(filter.ExpiresBefore.UTC()))
	}

	var total int
	if !opts.SkipTotalCount {
		var err error
		total, err = q.Clone().Count(ctx)
		if err != nil {
			return nil, mapError(err)
		}
	}

	if opts.Cursor != "" {
		cursorCreated, cursorID, err := decodeCursor(opts.Cursor)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		cursorCreated = cursorCreated.UTC()
		q = q.Where(ruleproposal.Or(
			ruleproposal.CreatedAtLT(cursorCreated),
			ruleproposal.And(
				ruleproposal.CreatedAtEQ(cursorCreated),
				ruleproposal.IDLT(cursorID),
			),
		))
	}

	limit := clampLimit(opts.Limit)
	rows, err := q.
		Order(
			ruleproposal.ByCreatedAt(entsql.OrderDesc()),
			ruleproposal.ByID(entsql.OrderDesc()),
		).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		nextCursor = encodeCursor(last.CreatedAt.UTC(), last.ID.String())
	}

	items := make([]store.RuleProposal, len(rows))
	for i, r := range rows {
		items[i] = *entRuleProposalToStore(r)
	}
	return &store.ListResult[store.RuleProposal]{
		Items:      items,
		TotalCount: total,
		NextCursor: nextCursor,
	}, nil
}

// CountPendingRuleProposalsByProposer counts proposals in status "pending" for
// proposerPrincipalID within projectID. Both projectID (non-nil UUID) and
// proposerPrincipalID are required; empty values return ErrInvalidInput.
func (s *RuleProposalStore) CountPendingRuleProposalsByProposer(ctx context.Context, projectID, proposerPrincipalID string) (int, error) {
	if strings.TrimSpace(projectID) == "" {
		return 0, fmt.Errorf("%w: project_id is required", store.ErrInvalidInput)
	}
	projectUUID, err := parseUUID(projectID)
	if err != nil {
		return 0, err
	}
	if projectUUID == uuid.Nil {
		return 0, fmt.Errorf("%w: project_id must not be nil UUID", store.ErrInvalidInput)
	}
	if strings.TrimSpace(proposerPrincipalID) == "" {
		return 0, fmt.Errorf("%w: proposer_principal_id is required", store.ErrInvalidInput)
	}
	count, err := s.client.RuleProposal.Query().
		Where(
			ruleproposal.ProjectIDEQ(projectUUID),
			ruleproposal.ProposerPrincipalIDEQ(proposerPrincipalID),
			ruleproposal.StatusEQ(ruleproposal.StatusPending),
		).
		Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return count, nil
}

// TransitionRuleProposalStatus performs a single atomic compare-and-set UPDATE
// (WHERE id = ? AND status = fromStatus) to transition a pending proposal to a
// terminal status (approved, rejected, withdrawn, stale, or expired).
// Single-use is structural: only fromStatus == "pending" and terminal toStatus
// values are accepted; any other pair returns ErrInvalidInput.
// Rows affected == 1 means the transition succeeded; 0 means either the row
// does not exist (ErrNotFound) or was already in a different status (false, nil).
// The returned RuleProposal is a post-transition read: outside WithTx it may
// reflect a later state or return ErrNotFound if deleted concurrently.
func (s *RuleProposalStore) TransitionRuleProposalStatus(
	ctx context.Context,
	id, fromStatus, toStatus string,
	tr store.RuleProposalTransition,
) (*store.RuleProposal, bool, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, false, err
	}
	if fromStatus != store.RuleProposalStatusPending {
		return nil, false, fmt.Errorf("%w: fromStatus must be %q (got %q)", store.ErrInvalidInput, store.RuleProposalStatusPending, fromStatus)
	}
	if !store.IsValidRuleProposalStatus(toStatus) || toStatus == store.RuleProposalStatusPending {
		return nil, false, fmt.Errorf("%w: toStatus must be a terminal status (got %q)", store.ErrInvalidInput, toStatus)
	}
	if len(tr.ApproverPrincipalKind) > 32 {
		return nil, false, fmt.Errorf("%w: approver_principal_kind exceeds 32 chars", store.ErrInvalidInput)
	}
	if len(tr.ApproverPrincipalID) > 128 {
		return nil, false, fmt.Errorf("%w: approver_principal_id exceeds 128 chars", store.ErrInvalidInput)
	}
	if len(tr.DecisionRef) > 256 {
		return nil, false, fmt.Errorf("%w: decision_ref exceeds 256 chars", store.ErrInvalidInput)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	decidedAt := now
	if tr.DecidedAt != nil && !tr.DecidedAt.IsZero() {
		decidedAt = tr.DecidedAt.UTC().Truncate(time.Microsecond)
	}

	upd := s.client.RuleProposal.Update().
		Where(
			ruleproposal.IDEQ(uid),
			ruleproposal.StatusEQ(ruleproposal.Status(fromStatus)),
		).
		SetStatus(ruleproposal.Status(toStatus)).
		SetUpdatedAt(now).
		SetDecidedAt(decidedAt)

	if tr.ApproverPrincipalKind != "" {
		upd.SetApproverPrincipalKind(tr.ApproverPrincipalKind)
	}
	if tr.ApproverPrincipalID != "" {
		upd.SetApproverPrincipalID(tr.ApproverPrincipalID)
	}
	if tr.DecisionRef != "" {
		upd.SetDecisionRef(tr.DecisionRef)
	}

	affected, err := upd.Save(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	if affected == 0 {
		exists, exErr := s.client.RuleProposal.Query().
			Where(ruleproposal.IDEQ(uid)).
			Exist(ctx)
		if exErr != nil {
			return nil, false, mapError(exErr)
		}
		if !exists {
			return nil, false, store.ErrNotFound
		}
		return nil, false, nil
	}

	row, err := s.client.RuleProposal.Get(ctx, uid)
	if err != nil {
		return nil, false, mapError(err)
	}
	return entRuleProposalToStore(row), true, nil
}

// deleteProjectRuleProposals removes all rule_proposals rows for projectID
// inside the caller's DeleteProject transaction. Idempotent when zero rows
// match.
func deleteProjectRuleProposals(ctx context.Context, client *ent.Client, projectID uuid.UUID) error {
	if _, err := client.RuleProposal.Delete().
		Where(ruleproposal.ProjectIDEQ(projectID)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}
