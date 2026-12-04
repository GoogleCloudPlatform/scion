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

package hubclient

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// RuleProposalService handles project-scoped rule proposal operations
// (/api/v1/projects/{projectId}/rule-proposals).
type RuleProposalService interface {
	// List returns rule proposals matching the filter criteria.
	List(ctx context.Context, opts *ListRuleProposalsOptions) (*ListRuleProposalsResponse, error)

	// Get retrieves a single rule proposal by ID.
	Get(ctx context.Context, id string) (*RuleProposalView, error)

	// Approve atomically approves a pending rule proposal (user-only).
	Approve(ctx context.Context, id string, req *ApproveRuleProposalRequest) (*ApproveRuleProposalResponse, error)

	// Reject rejects a pending rule proposal (user-only).
	Reject(ctx context.Context, id string, req *RejectRuleProposalRequest) (*RuleProposalView, error)

	// Withdraw withdraws a pending rule proposal (proposing agent only).
	Withdraw(ctx context.Context, id string, req *RejectRuleProposalRequest) (*RuleProposalView, error)
}

type ruleProposalService struct {
	c         *client
	projectID string
}

func (s *ruleProposalService) basePath() string {
	return fmt.Sprintf("/api/v1/projects/%s/rule-proposals", url.PathEscape(s.projectID))
}

// RuleProposalDiffView carries a lightweight before/after summary rendered
// from the stored proposal bytes for human review on updates/enables.
type RuleProposalDiffView struct {
	TargetName   string         `json:"targetName,omitempty"`
	TargetStatus string         `json:"targetStatus,omitempty"`
	Before       map[string]any `json:"before,omitempty"`
	After        map[string]any `json:"after,omitempty"`
}

// RuleProposalView is the HTTP representation of a rule proposal.
type RuleProposalView struct {
	ID                    string                `json:"id"`
	ProjectID             string                `json:"projectId"`
	Consumer              string                `json:"consumer"`
	TargetID              *string               `json:"targetId,omitempty"`
	BaseRevision          *int64                `json:"baseRevision,omitempty"`
	BaseTargetDigest      string                `json:"baseTargetDigest,omitempty"`
	Verb                  string                `json:"verb"`
	Content               string                `json:"content"`
	ContentDigest         string                `json:"contentDigest"`
	ProposerPrincipalKind string                `json:"proposerPrincipalKind"`
	ProposerPrincipalID   string                `json:"proposerPrincipalId"`
	ProposerLabel         string                `json:"proposerLabel"`
	ProposerDeleted       bool                  `json:"proposerDeleted"`
	Status                string                `json:"status"`
	ApproverPrincipalKind *string               `json:"approverPrincipalKind,omitempty"`
	ApproverPrincipalID   *string               `json:"approverPrincipalId,omitempty"`
	DecisionRef           *string               `json:"decisionRef,omitempty"`
	DecidedAt             *time.Time            `json:"decidedAt,omitempty"`
	CreatedAt             time.Time             `json:"createdAt"`
	UpdatedAt             time.Time             `json:"updatedAt"`
	ExpiresAt             time.Time             `json:"expiresAt"`
	Summary               string                `json:"summary"`
	Diff                  *RuleProposalDiffView `json:"diff,omitempty"`
	GovernsProposer       bool                  `json:"governsProposer,omitempty"`
	GovernsProposerReason string                `json:"governsProposerReason,omitempty"`
}

// RuleProposalSubmitResponse is returned with HTTP 202 Accepted when an agent
// trigger mutation is routed to the proposal path.
type RuleProposalSubmitResponse struct {
	Proposed    bool             `json:"proposed"`
	Proposal    RuleProposalView `json:"proposal"`
	DecisionRef string           `json:"decisionRef,omitempty"`
}

// RuleProposalSubmittedError is returned by TriggerService mutating methods
// when the Hub accepts an agent's submission as a pending rule proposal
// (HTTP 202 Accepted) rather than mutating the active trigger directly.
type RuleProposalSubmittedError struct {
	Response RuleProposalSubmitResponse
}

// EffectiveDecisionRef returns the decision reference from the top-level
// response or falls back to the embedded proposal's DecisionRef.
func (e *RuleProposalSubmittedError) EffectiveDecisionRef() string {
	if e == nil {
		return ""
	}
	if ref := strings.TrimSpace(e.Response.DecisionRef); ref != "" {
		return ref
	}
	if e.Response.Proposal.DecisionRef != nil {
		return strings.TrimSpace(*e.Response.Proposal.DecisionRef)
	}
	return ""
}

func (e *RuleProposalSubmittedError) Error() string {
	if e == nil {
		return "submitted for approval"
	}
	id := strings.TrimSpace(e.Response.Proposal.ID)
	dec := e.EffectiveDecisionRef()
	if dec != "" {
		return fmt.Sprintf("submitted for approval (proposal %s, decision %s)", id, dec)
	}
	if id != "" {
		return fmt.Sprintf("submitted for approval (proposal %s)", id)
	}
	return "submitted for approval"
}

func decodeRuleProposalSubmitted(resp *http.Response) error {
	sub, err := apiclient.DecodeRequired[RuleProposalSubmitResponse](resp)
	if err != nil {
		return err
	}
	if !sub.Proposed && strings.TrimSpace(sub.Proposal.ID) == "" {
		return fmt.Errorf("hub returned 202 Accepted without a rule proposal payload")
	}
	return &RuleProposalSubmittedError{Response: *sub}
}

// ListRuleProposalsOptions configures rule proposal listing.
type ListRuleProposalsOptions struct {
	Consumer string
	Status   string
	TargetID string
	Page     apiclient.PageOptions
}

// ListRuleProposalsResponse is the response from GET .../rule-proposals.
type ListRuleProposalsResponse struct {
	Scope      string             `json:"scope,omitempty"`
	Proposals  []RuleProposalView `json:"proposals"`
	NextCursor string             `json:"nextCursor,omitempty"`
	TotalCount int                `json:"totalCount"`
	ServerTime time.Time          `json:"serverTime"`
}

// ApproveRuleProposalRequest is the request body for POST .../rule-proposals/{id}/approve.
type ApproveRuleProposalRequest struct {
	ContentDigest string `json:"contentDigest"`
	BaseRevision  *int64 `json:"baseRevision,omitempty"`
}

// ApproveRuleProposalResponse is returned on HTTP 200 after an atomic approval.
type ApproveRuleProposalResponse struct {
	Proposal RuleProposalView `json:"proposal"`
	Trigger  *Trigger         `json:"trigger,omitempty"`
}

// RejectRuleProposalRequest is the optional request body for reject and withdraw.
type RejectRuleProposalRequest struct {
	Reason string `json:"reason,omitempty"`
}

type ruleProposalEnvelopeResponse struct {
	Proposal RuleProposalView `json:"proposal"`
}

func (s *ruleProposalService) List(ctx context.Context, opts *ListRuleProposalsOptions) (*ListRuleProposalsResponse, error) {
	query := url.Values{}
	if opts != nil {
		if opts.Consumer != "" {
			query.Set("consumer", opts.Consumer)
		}
		if opts.Status != "" {
			query.Set("status", opts.Status)
		}
		if opts.TargetID != "" {
			query.Set("targetId", opts.TargetID)
		}
		opts.Page.ToQuery(query)
	}
	resp, err := s.c.getWithQuery(ctx, s.basePath(), query, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListRuleProposalsResponse](resp)
}

func (s *ruleProposalService) Get(ctx context.Context, id string) (*RuleProposalView, error) {
	resp, err := s.c.get(ctx, s.basePath()+"/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	env, err := apiclient.DecodeRequired[ruleProposalEnvelopeResponse](resp)
	if err != nil {
		return nil, err
	}
	return &env.Proposal, nil
}

func (s *ruleProposalService) Approve(ctx context.Context, id string, req *ApproveRuleProposalRequest) (*ApproveRuleProposalResponse, error) {
	if req == nil {
		req = &ApproveRuleProposalRequest{}
	}
	resp, err := s.c.post(ctx, s.basePath()+"/"+url.PathEscape(id)+"/approve", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ApproveRuleProposalResponse](resp)
}

func (s *ruleProposalService) Reject(ctx context.Context, id string, req *RejectRuleProposalRequest) (*RuleProposalView, error) {
	var body any
	if req != nil && strings.TrimSpace(req.Reason) != "" {
		body = req
	}
	resp, err := s.c.post(ctx, s.basePath()+"/"+url.PathEscape(id)+"/reject", body, nil)
	if err != nil {
		return nil, err
	}
	env, err := apiclient.DecodeRequired[ruleProposalEnvelopeResponse](resp)
	if err != nil {
		return nil, err
	}
	return &env.Proposal, nil
}

func (s *ruleProposalService) Withdraw(ctx context.Context, id string, req *RejectRuleProposalRequest) (*RuleProposalView, error) {
	var body any
	if req != nil && strings.TrimSpace(req.Reason) != "" {
		body = req
	}
	resp, err := s.c.post(ctx, s.basePath()+"/"+url.PathEscape(id)+"/withdraw", body, nil)
	if err != nil {
		return nil, err
	}
	env, err := apiclient.DecodeRequired[ruleProposalEnvelopeResponse](resp)
	if err != nil {
		return nil, err
	}
	return &env.Proposal, nil
}
