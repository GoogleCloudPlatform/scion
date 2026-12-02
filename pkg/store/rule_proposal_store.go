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

package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// RuleProposalConsumer enumerates the registered consumer identifiers for
// consumer-neutral rule_proposals records (ptone/scion#10464).
const (
	RuleProposalConsumerTrigger       = "trigger"
	RuleProposalConsumerMessagePolicy = "message_policy"
)

// RuleProposalConsumers is the canonical list of valid rule proposal consumers.
var RuleProposalConsumers = []string{
	RuleProposalConsumerTrigger,
	RuleProposalConsumerMessagePolicy,
}

// RuleProposalVerb enumerates allowed rule proposal mutation verbs.
const (
	RuleProposalVerbCreate     = "create"
	RuleProposalVerbUpdate     = "update"
	RuleProposalVerbDelete     = "delete"
	RuleProposalVerbEnable     = "enable"
	RuleProposalVerbModeChange = "mode_change"
)

// RuleProposalStatus enumerates the lifecycle states of a rule proposal.
const (
	RuleProposalStatusPending   = "pending"
	RuleProposalStatusApproved  = "approved"
	RuleProposalStatusRejected  = "rejected"
	RuleProposalStatusWithdrawn = "withdrawn"
	RuleProposalStatusStale     = "stale"
	RuleProposalStatusExpired   = "expired"
)

// Operational bounds for rule proposals.
const (
	// MaxRuleProposalContentBytes caps the verbatim JSON content stored in a
	// rule_proposal row. Must be at least as large as the largest trigger
	// payload/actions bound (MaxTriggerActionsBytes) and message-policy rule/
	// chain bound (MaxMessagePolicyChainBytes).
	MaxRuleProposalContentBytes = 128 * 1024

	// RuleProposalDigestPrefix is the self-describing algorithm prefix used by
	// ComputeRuleProposalDigest ("sha256:<64 lowercase hex chars>").
	RuleProposalDigestPrefix = "sha256:"
)

// IsValidRuleProposalConsumer reports whether consumer is a registered
// RuleProposal consumer identifier.
func IsValidRuleProposalConsumer(consumer string) bool {
	for _, valid := range RuleProposalConsumers {
		if consumer == valid {
			return true
		}
	}
	return false
}

// IsValidRuleProposalVerb reports whether verb is a valid rule proposal verb.
func IsValidRuleProposalVerb(verb string) bool {
	switch verb {
	case RuleProposalVerbCreate,
		RuleProposalVerbUpdate,
		RuleProposalVerbDelete,
		RuleProposalVerbEnable,
		RuleProposalVerbModeChange:
		return true
	default:
		return false
	}
}

// IsValidRuleProposalStatus reports whether status is a valid rule proposal
// lifecycle status.
func IsValidRuleProposalStatus(status string) bool {
	switch status {
	case RuleProposalStatusPending,
		RuleProposalStatusApproved,
		RuleProposalStatusRejected,
		RuleProposalStatusWithdrawn,
		RuleProposalStatusStale,
		RuleProposalStatusExpired:
		return true
	default:
		return false
	}
}

// ComputeRuleProposalDigest computes the canonical SHA-256 content digest
// ("sha256:<64 lowercase hex>") over the exact UTF-8 bytes of content.
func ComputeRuleProposalDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return RuleProposalDigestPrefix + hex.EncodeToString(sum[:])
}

// RuleProposal represents one consumer-neutral rule change proposal submitted
// by an agent principal for human approval (ptone/scion#10464).
type RuleProposal struct {
	ID                    string     `json:"id"`
	ProjectID             string     `json:"projectId"`
	Consumer              string     `json:"consumer"`
	TargetID              *string    `json:"targetId,omitempty"`
	BaseRevision          *int64     `json:"baseRevision,omitempty"`
	Verb                  string     `json:"verb"`
	Content               string     `json:"content"`
	ContentDigest         string     `json:"contentDigest"`
	ProposerPrincipalKind string     `json:"proposerPrincipalKind"`
	ProposerPrincipalID   string     `json:"proposerPrincipalId"`
	Status                string     `json:"status"`
	ApproverPrincipalKind *string    `json:"approverPrincipalKind,omitempty"`
	ApproverPrincipalID   *string    `json:"approverPrincipalId,omitempty"`
	DecisionRef           *string    `json:"decisionRef,omitempty"`
	DecidedAt             *time.Time `json:"decidedAt,omitempty"`
	CreatedAt             time.Time  `json:"createdAt"`
	UpdatedAt             time.Time  `json:"updatedAt"`
	ExpiresAt             time.Time  `json:"expiresAt"`
}

// RuleProposalFilter specifies optional filters for ListRuleProposals.
type RuleProposalFilter struct {
	ProjectID           string
	Consumer            string
	Status              string
	ProposerPrincipalID string
	TargetID            string
	DecisionRef         string
	ExpiresBefore       *time.Time
}

// RuleProposalTransition carries optional metadata recorded atomically when
// transitioning a proposal's status via TransitionRuleProposalStatus.
type RuleProposalTransition struct {
	ApproverPrincipalKind string
	ApproverPrincipalID   string
	DecisionRef           string
	DecidedAt             *time.Time
}

// RuleProposalStore defines persistence operations for consumer-neutral rule
// proposals (ptone/scion#10464).
type RuleProposalStore interface {
	// CreateRuleProposal persists a new rule proposal in status "pending".
	// Validates consumer, verb, target_id/base_revision consistency
	// (verb=="create" <=> target_id==nil && base_revision==nil), JSON content,
	// content_digest, proposer, and expires_at. Populates ID, ContentDigest
	// (if empty), Status, CreatedAt, and UpdatedAt on proposal.
	CreateRuleProposal(ctx context.Context, proposal *RuleProposal) error

	// GetRuleProposal retrieves a rule proposal by UUID.
	// Returns ErrNotFound if no matching row exists.
	GetRuleProposal(ctx context.Context, id string) (*RuleProposal, error)

	// ListRuleProposals lists proposals matching filter, ordered newest-first
	// (created_at DESC, id DESC) with keyset pagination via opts.Cursor.
	ListRuleProposals(ctx context.Context, filter RuleProposalFilter, opts ListOptions) (*ListResult[RuleProposal], error)

	// CountPendingRuleProposalsByProposer returns the count of proposals in
	// status "pending" for proposerPrincipalID within projectID. Both projectID
	// (valid non-nil UUID) and proposerPrincipalID are required; empty values
	// return ErrInvalidInput.
	CountPendingRuleProposalsByProposer(ctx context.Context, projectID, proposerPrincipalID string) (int, error)

	// TransitionRuleProposalStatus atomically transitions a proposal from
	// pending to a terminal status (approved, rejected, withdrawn, stale, or
	// expired) via a single conditional UPDATE (WHERE id = ? AND status = fromStatus).
	// Single-use is structural: only fromStatus == "pending" and terminal
	// toStatus values are accepted; any other pair returns ErrInvalidInput.
	// Returns (updated, true, nil) when exactly 1 row transitioned,
	// (nil, false, nil) when the row exists in a different status (no change),
	// or (nil, false, ErrNotFound) when the proposal ID does not exist.
	// The returned RuleProposal is a post-transition read: outside WithTx it
	// may reflect a later state or return ErrNotFound if deleted concurrently.
	TransitionRuleProposalStatus(ctx context.Context, id, fromStatus, toStatus string, tr RuleProposalTransition) (*RuleProposal, bool, error)
}
