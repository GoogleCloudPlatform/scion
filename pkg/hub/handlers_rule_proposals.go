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
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var (
	errProposalStale             = errors.New("rule proposal is stale")
	errProposalExpired           = errors.New("rule proposal is expired")
	errProposalNotPending        = errors.New("rule proposal is no longer pending")
	errApproverPermissionRevoked = errors.New("approver permission revoked before commit")
)

// ListRuleProposalsResponse is the response body for
// GET /api/v1/projects/{projectId}/rule-proposals.
type ListRuleProposalsResponse struct {
	Scope      string             `json:"scope,omitempty"`
	Proposals  []RuleProposalView `json:"proposals"`
	NextCursor string             `json:"nextCursor,omitempty"`
	TotalCount int                `json:"totalCount"`
	ServerTime time.Time          `json:"serverTime"`
}

// ApproveRuleProposalRequest is the request body for
// POST /api/v1/projects/{projectId}/rule-proposals/{id}/approve.
type ApproveRuleProposalRequest struct {
	ContentDigest string `json:"contentDigest"`
	BaseRevision  *int64 `json:"baseRevision,omitempty"`
}

// ApproveRuleProposalResponse is returned on HTTP 200 after an atomic approval.
type ApproveRuleProposalResponse struct {
	Proposal RuleProposalView `json:"proposal"`
	Trigger  *TriggerResponse `json:"trigger,omitempty"`
}

// RejectRuleProposalRequest is the optional body for reject/withdraw endpoints.
type RejectRuleProposalRequest struct {
	Reason string `json:"reason,omitempty"`
}

// handleRuleProposals routes requests under
// /api/v1/projects/{projectId}/rule-proposals[/{id}[/{action}]].
func (s *Server) handleRuleProposals(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	s.requireExperiment(experiments.RuleProposals, func(w http.ResponseWriter, r *http.Request) {
		identity := GetIdentityFromContext(r.Context())
		if identity == nil || isNilIdentity(identity) {
			Unauthorized(w)
			return
		}
		if !checkAgentReadScope(w, r) {
			return
		}
		if agentIdent := GetAgentIdentityFromContext(r.Context()); agentIdent != nil {
			if agentIdent.ProjectID() != projectID {
				Forbidden(w)
				return
			}
		}

		if subPath == "" {
			if r.Method != http.MethodGet {
				MethodNotAllowed(w, http.MethodGet)
				return
			}
			s.listRuleProposals(w, r, projectID)
			return
		}

		parts := strings.SplitN(subPath, "/", 2)
		proposalID := parts[0]
		action := ""
		if len(parts) > 1 {
			action = parts[1]
		}

		switch action {
		case "":
			if r.Method != http.MethodGet {
				MethodNotAllowed(w, http.MethodGet)
				return
			}
			s.getRuleProposal(w, r, projectID, proposalID)
		case "approve":
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleApproveRuleProposal(w, r, projectID, proposalID)
		case "reject":
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleRejectRuleProposal(w, r, projectID, proposalID)
		case "withdraw":
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleWithdrawRuleProposal(w, r, projectID, proposalID)
		default:
			NotFound(w, "Rule proposal action")
		}
	})(w, r)
}

func (s *Server) authorizeRuleProposalRead(w http.ResponseWriter, r *http.Request, projectID string) (isAgent bool, agentID string, ok bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil || isNilIdentity(identity) {
		Unauthorized(w)
		return false, "", false
	}
	switch identity.Type() {
	case "agent":
		if err := s.agentStanding(ctx, identity.ID()); err != nil {
			Forbidden(w)
			return false, "", false
		}
		return true, identity.ID(), true
	case "user", "dev", "federated_user":
		// O6: users require trigger.create to view proposed content (readers
		// without trigger.create must not see proposed content).
		if s.triggerAccessDecision(ctx, projectID, ActionCreate, nil).allowed {
			return false, "", true
		}
		writeForbidden(w, "You don't have permission to read rule proposals in this project")
		return false, "", false
	default:
		Forbidden(w)
		return false, "", false
	}
}

func (s *Server) listRuleProposals(w http.ResponseWriter, r *http.Request, projectID string) {
	ctx := r.Context()
	isAgent, agentID, ok := s.authorizeRuleProposalRead(w, r, projectID)
	if !ok {
		return
	}

	q := r.URL.Query()
	reqConsumer := strings.TrimSpace(q.Get("consumer"))
	if reqConsumer != "" && reqConsumer != store.RuleProposalConsumerTrigger {
		// O-6: only trigger proposals are served on this consumer surface.
		writeJSON(w, http.StatusOK, ListRuleProposalsResponse{
			Scope: func() string {
				if isAgent {
					return "caller"
				}
				return ""
			}(),
			Proposals:  []RuleProposalView{},
			ServerTime: time.Now().UTC(),
		})
		return
	}
	filter := store.RuleProposalFilter{
		ProjectID: projectID,
		Consumer:  store.RuleProposalConsumerTrigger,
		Status:    strings.TrimSpace(q.Get("status")),
		TargetID:  strings.TrimSpace(q.Get("targetId")),
	}
	scope := ""
	if isAgent {
		filter.ProposerPrincipalID = agentID
		scope = "caller"
	}

	res, err := s.store.ListRuleProposals(ctx, filter, listOptionsFromQuery(q))
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			ValidationError(w, err.Error(), nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	views := make([]RuleProposalView, len(res.Items))
	for i := range res.Items {
		views[i] = s.buildRuleProposalView(ctx, &res.Items[i])
	}
	writeJSON(w, http.StatusOK, ListRuleProposalsResponse{
		Scope:      scope,
		Proposals:  views,
		NextCursor: res.NextCursor,
		TotalCount: res.TotalCount,
		ServerTime: time.Now().UTC(),
	})
}

func (s *Server) getRuleProposal(w http.ResponseWriter, r *http.Request, projectID, proposalID string) {
	ctx := r.Context()
	isAgent, agentID, ok := s.authorizeRuleProposalRead(w, r, projectID)
	if !ok {
		return
	}

	prop, err := s.store.GetRuleProposal(ctx, proposalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Rule proposal")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if prop.ProjectID != projectID || prop.Consumer != store.RuleProposalConsumerTrigger {
		NotFound(w, "Rule proposal")
		return
	}
	if isAgent && prop.ProposerPrincipalID != agentID {
		NotFound(w, "Rule proposal")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"proposal": s.buildRuleProposalView(ctx, prop),
	})
}

func (s *Server) handleApproveRuleProposal(w http.ResponseWriter, r *http.Request, projectID, proposalID string) {
	var req ApproveRuleProposalRequest
	if !readTriggerRequestJSON(w, r, &req) {
		return
	}
	s.approveRuleProposalCore(w, r, projectID, proposalID, req)
}

func (s *Server) checkApproverPermissionsInTx(ctx context.Context, tx store.Store, projectID, verb string, userIdent UserIdentity) bool {
	if s.authzService == nil {
		return false
	}
	txAuthz := s.authzService.WithStore(tx)
	checkPerm := func(action Action) bool {
		dec := txAuthz.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(userIdent),
			Credential: credentialContextForIdentity(userIdent),
			Resource:   triggerResource(projectID),
			Action:     action,
			Permission: "trigger." + string(action),
		})
		return dec.Allowed
	}
	if !checkPerm(ActionCreate) {
		return false
	}
	switch verb {
	case store.RuleProposalVerbUpdate, store.RuleProposalVerbEnable:
		return checkPerm(ActionUpdate)
	case store.RuleProposalVerbDelete:
		return checkPerm(ActionDelete)
	default:
		return true
	}
}

// approveRuleProposalCore executes the single-use atomic approval flow for a
// trigger rule proposal (design §3.6.2(3), §7.1, §7.3).
func (s *Server) approveRuleProposalCore(w http.ResponseWriter, r *http.Request, projectID, proposalID string, req ApproveRuleProposalRequest) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil || isNilIdentity(identity) {
		Unauthorized(w)
		return
	}
	if identity.Type() == "agent" {
		writeForbidden(w, "Agents cannot approve rule proposals")
		return
	}
	userIdent, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return
	}
	if !s.triggerAccessDecision(ctx, projectID, ActionCreate, nil).allowed {
		writeForbidden(w, "Approving trigger proposals requires trigger.create in this project")
		return
	}

	prop, err := s.store.GetRuleProposal(ctx, proposalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Rule proposal")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if prop.ProjectID != projectID || prop.Consumer != store.RuleProposalConsumerTrigger {
		NotFound(w, "Rule proposal")
		return
	}

	// Verb-specific permission check before doing any authoring validation.
	switch prop.Verb {
	case store.RuleProposalVerbUpdate, store.RuleProposalVerbEnable:
		if !s.triggerAccessDecision(ctx, projectID, ActionUpdate, nil).allowed {
			writeForbidden(w, "Approving this proposal requires trigger.update in this project")
			return
		}
	case store.RuleProposalVerbDelete:
		if !s.triggerAccessDecision(ctx, projectID, ActionDelete, nil).allowed {
			writeForbidden(w, "Approving this proposal requires trigger.delete in this project")
			return
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	if prop.Status != store.RuleProposalStatusPending {
		writeError(w, http.StatusConflict, ErrCodeProposalNotPending,
			fmt.Sprintf("proposal is already %s and cannot be approved", prop.Status),
			map[string]any{"status": prop.Status})
		return
	}
	if !prop.ExpiresAt.After(now) {
		_, _, _ = s.store.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusExpired, store.RuleProposalTransition{DecidedAt: &now})
		s.closeRuleProposalDecisionCard(ctx, prop, "proposal expired")
		writeError(w, http.StatusConflict, ErrCodeProposalExpired, "proposal has expired and cannot be approved", nil)
		return
	}

	// Verify content digest integrity and caller-supplied digest binding.
	reqDigest := strings.TrimSpace(req.ContentDigest)
	if reqDigest == "" {
		ValidationError(w, "contentDigest is required to approve a rule proposal", map[string]any{"field": "contentDigest"})
		return
	}
	computedDigest := store.ComputeRuleProposalDigest([]byte(prop.Content))
	if computedDigest != prop.ContentDigest || reqDigest != prop.ContentDigest {
		_, _, _ = s.store.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusStale, store.RuleProposalTransition{DecidedAt: &now})
		s.closeRuleProposalDecisionCard(ctx, prop, "proposal stale (content digest mismatch)")
		writeError(w, http.StatusConflict, ErrCodeProposalStale, "proposal content digest mismatch; proposal marked stale", nil)
		return
	}
	if req.BaseRevision != nil && (prop.BaseRevision == nil || *req.BaseRevision != *prop.BaseRevision) {
		_, _, _ = s.store.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusStale, store.RuleProposalTransition{DecidedAt: &now})
		s.closeRuleProposalDecisionCard(ctx, prop, "proposal stale (base revision mismatch)")
		writeError(w, http.StatusConflict, ErrCodeProposalStale, "proposal base revision mismatch; proposal marked stale", nil)
		return
	}

	// Extract verbatim stored bytes (NEVER re-serialize!).
	baseBinding, rawPayload, envErr := extractProposalEnvelope(prop)
	if envErr != nil {
		_, _, _ = s.store.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusStale, store.RuleProposalTransition{DecidedAt: &now})
		closeReason := "proposal stale (corrupt envelope)"
		if errors.Is(envErr, errProposalPredatesRevisionBinding) {
			closeReason = "proposal stale (predates revision binding)"
		}
		s.closeRuleProposalDecisionCard(ctx, prop, closeReason)
		writeError(w, http.StatusConflict, ErrCodeProposalStale, envErr.Error(), nil)
		return
	}

	markStaleAndWrite := func(msg string) {
		_, _, _ = s.store.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusStale, store.RuleProposalTransition{DecidedAt: &now})
		s.closeRuleProposalDecisionCard(ctx, prop, "proposal stale")
		writeError(w, http.StatusConflict, ErrCodeProposalStale, msg, nil)
	}

	decisionRef := ""
	if prop.DecisionRef != nil {
		decisionRef = *prop.DecisionRef
	}
	approverKind := store.DelegationPrincipalUser
	approverID := userIdent.ID()
	var finalProp *store.RuleProposal

	// Build shared proposal-approval transaction hooks wrapping the ordinary
	// trigger authoring cores (R3/R4).
	makeApprovalHooks := func(checkExistingTarget bool) *TriggerTxHooks {
		return &TriggerTxHooks{
			BeforeTx: s.ruleProposalApproveBeforeTxHook,
			BeforeWrite: func(tx store.Store) error {
				// 1. Re-check approver permission AT COMMIT inside tx (design §7.3 Q3).
				if !s.checkApproverPermissionsInTx(ctx, tx, projectID, prop.Verb, userIdent) {
					return errApproverPermissionRevoked
				}
				// 2. Re-read proposal inside tx and re-verify pending, expiry, and digest.
				curProp, gerr := tx.GetRuleProposal(ctx, prop.ID)
				if gerr != nil {
					return gerr
				}
				if curProp.Status != store.RuleProposalStatusPending {
					return errProposalNotPending
				}
				if !curProp.ExpiresAt.After(now) {
					return errProposalExpired
				}
				if store.ComputeRuleProposalDigest([]byte(curProp.Content)) != curProp.ContentDigest || reqDigest != curProp.ContentDigest {
					return errProposalStale
				}
				// 3. For existing-target verbs, re-verify base revision and canonical
				// target projection digest inside the same tx (design §7.3 Q1/Q3).
				if checkExistingTarget {
					curTr, terr := tx.GetTrigger(ctx, *prop.TargetID)
					if terr != nil {
						if errors.Is(terr, store.ErrNotFound) {
							return errProposalStale
						}
						return terr
					}
					if curTr.ProjectID != projectID || curTr.Revision != *prop.BaseRevision || baseBinding.Revision != *prop.BaseRevision {
						return errProposalStale
					}
					liveDigest, derr := computeTriggerTargetDigest(curTr)
					if derr != nil || liveDigest != baseBinding.TargetDigest {
						return errProposalStale
					}
				}
				if s.ruleProposalApproveBeforeWriteHook != nil {
					s.ruleProposalApproveBeforeWriteHook(ctx)
				}
				return nil
			},
			AfterWrite: func(tx store.Store, auditTargetID string) error {
				// 4. Atomic single-use CAS transition pending -> approved INSIDE the same tx.
				trProp, transitioned, terr := tx.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusApproved, store.RuleProposalTransition{
					ApproverPrincipalKind: approverKind,
					ApproverPrincipalID:   approverID,
					DecidedAt:             &now,
				})
				if terr != nil {
					return terr
				}
				if !transitioned {
					return errProposalNotPending
				}
				finalProp = trProp
				// 5. Audit record inside the same tx (proposer, approver, decision, content hash).
				audit := newRuleProposalAudit(ctx, mutationTypeRuleProposalApprove, prop.ID, map[string]any{
					"proposal_id":    prop.ID,
					"project_id":     projectID,
					"consumer":       prop.Consumer,
					"verb":           prop.Verb,
					"target_id":      auditTargetID,
					"proposer_id":    prop.ProposerPrincipalID,
					"approver_id":    approverID,
					"decision":       "approved",
					"content_digest": prop.ContentDigest,
				})
				return tx.CreateMutationAudit(ctx, audit)
			},
			HandleTxErr: func(w http.ResponseWriter, txErr error) bool {
				switch {
				case errors.Is(txErr, errApproverPermissionRevoked):
					writeForbidden(w, "Approver no longer holds required trigger permissions in this project")
					return true
				case errors.Is(txErr, errProposalStale), errors.Is(txErr, store.ErrRevisionConflict),
					(checkExistingTarget && errors.Is(txErr, store.ErrNotFound)):
					markStaleAndWrite("proposal is stale due to target or content drift")
					return true
				case errors.Is(txErr, errProposalExpired):
					_, _, _ = s.store.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusExpired, store.RuleProposalTransition{DecidedAt: &now})
					s.closeRuleProposalDecisionCard(ctx, prop, "proposal expired")
					writeError(w, http.StatusConflict, ErrCodeProposalExpired, "proposal has expired and cannot be approved", nil)
					return true
				case errors.Is(txErr, errProposalNotPending):
					writeError(w, http.StatusConflict, ErrCodeProposalNotPending, "proposal was already decided concurrently", nil)
					return true
				default:
					return false
				}
			},
			AuditCause: &triggerAuditCause{
				ProposalID:  prop.ID,
				DecisionRef: decisionRef,
			},
		}
	}

	loadAndCheckExistingTarget := func() (*store.Trigger, bool) {
		if prop.TargetID == nil || prop.BaseRevision == nil {
			markStaleAndWrite("proposal missing target or base revision")
			return nil, false
		}
		tr, gerr := s.store.GetTrigger(ctx, *prop.TargetID)
		if gerr != nil || tr == nil || tr.ProjectID != projectID {
			if gerr != nil && !errors.Is(gerr, store.ErrNotFound) && !errors.Is(gerr, store.ErrInvalidInput) {
				writeErrorFromErr(w, gerr, "")
				return nil, false
			}
			markStaleAndWrite("target trigger no longer exists; proposal marked stale")
			return nil, false
		}
		liveDigest, derr := computeTriggerTargetDigest(tr)
		if derr != nil || tr.Revision != *prop.BaseRevision || baseBinding.Revision != *prop.BaseRevision || liveDigest != baseBinding.TargetDigest {
			markStaleAndWrite("target trigger changed since proposal was created; proposal marked stale")
			return nil, false
		}
		return tr, true
	}

	var appliedTr *store.Trigger
	switch prop.Verb {
	case store.RuleProposalVerbCreate:
		var creq CreateTriggerRequest
		if err := decodeCanonicalProposalJSON(rawPayload, &creq); err != nil {
			markStaleAndWrite("stored create proposal content is not canonical: " + err.Error())
			return
		}
		tr, ok := s.createTriggerCore(w, r, projectID, &creq, nil, makeApprovalHooks(false))
		if !ok {
			return
		}
		appliedTr = tr

	case store.RuleProposalVerbUpdate:
		tr, ok := loadAndCheckExistingTarget()
		if !ok {
			return
		}
		var ureq UpdateTriggerRequest
		if err := decodeCanonicalProposalJSON(rawPayload, &ureq); err != nil {
			markStaleAndWrite("stored update proposal content is not canonical: " + err.Error())
			return
		}
		updated, ok := s.updateTriggerCore(w, r, projectID, tr, &ureq, *prop.BaseRevision, makeApprovalHooks(true))
		if !ok {
			return
		}
		appliedTr = updated

	case store.RuleProposalVerbEnable:
		var epayload ruleProposalEnablePayload
		if err := decodeCanonicalProposalJSON(rawPayload, &epayload); err != nil {
			markStaleAndWrite("stored enable proposal content is not canonical: " + err.Error())
			return
		}
		tr, ok := loadAndCheckExistingTarget()
		if !ok {
			return
		}
		if epayload.Enabled {
			if tr.Status != store.TriggerStatusPaused {
				markStaleAndWrite("target trigger is no longer paused; proposal marked stale")
				return
			}
			resumed, ok := s.resumeTriggerCore(w, r, projectID, tr, *prop.BaseRevision, makeApprovalHooks(true))
			if !ok {
				return
			}
			appliedTr = resumed
		} else {
			if tr.Status != store.TriggerStatusActive {
				markStaleAndWrite("target trigger is no longer active; proposal marked stale")
				return
			}
			paused, ok := s.pauseTriggerCore(w, r, projectID, tr, *prop.BaseRevision, makeApprovalHooks(true))
			if !ok {
				return
			}
			appliedTr = paused
		}

	case store.RuleProposalVerbDelete:
		tr, ok := loadAndCheckExistingTarget()
		if !ok {
			return
		}
		if !s.deleteTriggerCore(w, r, projectID, tr, *prop.BaseRevision, makeApprovalHooks(true)) {
			return
		}

	default:
		ValidationError(w, fmt.Sprintf("unsupported proposal verb %q", prop.Verb), nil)
		return
	}

	s.closeRuleProposalDecisionCard(ctx, finalProp, "proposal approved")

	resp := ApproveRuleProposalResponse{
		Proposal: s.buildRuleProposalView(ctx, finalProp),
	}
	if appliedTr != nil {
		trResp := buildTriggerResponse(s.newExecRevealer(ctx), *appliedTr)
		resp.Trigger = &trResp
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRejectRuleProposal(w http.ResponseWriter, r *http.Request, projectID, proposalID string) {
	var req RejectRuleProposalRequest
	if r.Body != nil && r.ContentLength != 0 {
		if !readTriggerRequestJSON(w, r, &req) {
			return
		}
	}
	s.rejectRuleProposalCore(w, r, projectID, proposalID, req.Reason)
}

func (s *Server) rejectRuleProposalCore(w http.ResponseWriter, r *http.Request, projectID, proposalID, reason string) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil || isNilIdentity(identity) {
		Unauthorized(w)
		return
	}
	if identity.Type() == "agent" {
		writeForbidden(w, "Agents cannot reject rule proposals (use withdraw)")
		return
	}
	userIdent, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return
	}
	if !s.triggerAccessDecision(ctx, projectID, ActionCreate, nil).allowed {
		writeForbidden(w, "Rejecting trigger proposals requires trigger.create in this project")
		return
	}

	prop, err := s.store.GetRuleProposal(ctx, proposalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Rule proposal")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if prop.ProjectID != projectID || prop.Consumer != store.RuleProposalConsumerTrigger {
		NotFound(w, "Rule proposal")
		return
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	var updated *store.RuleProposal
	txErr := s.store.WithTx(ctx, func(tx store.Store) error {
		trProp, transitioned, terr := tx.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusRejected, store.RuleProposalTransition{
			ApproverPrincipalKind: store.DelegationPrincipalUser,
			ApproverPrincipalID:   userIdent.ID(),
			DecidedAt:             &now,
		})
		if terr != nil {
			return terr
		}
		if !transitioned {
			return errProposalNotPending
		}
		updated = trProp
		audit := newRuleProposalAudit(ctx, mutationTypeRuleProposalReject, prop.ID, map[string]any{
			"proposal_id":    prop.ID,
			"project_id":     projectID,
			"consumer":       prop.Consumer,
			"verb":           prop.Verb,
			"proposer_id":    prop.ProposerPrincipalID,
			"approver_id":    userIdent.ID(),
			"decision":       "rejected",
			"reason":         reason,
			"content_digest": prop.ContentDigest,
		})
		return tx.CreateMutationAudit(ctx, audit)
	})
	if txErr != nil {
		if errors.Is(txErr, errProposalNotPending) {
			writeError(w, http.StatusConflict, ErrCodeProposalNotPending, "proposal is no longer pending", nil)
			return
		}
		writeErrorFromErr(w, txErr, "")
		return
	}

	s.closeRuleProposalDecisionCard(ctx, updated, "proposal rejected")
	writeJSON(w, http.StatusOK, map[string]any{
		"proposal": s.buildRuleProposalView(ctx, updated),
	})
}

func (s *Server) handleWithdrawRuleProposal(w http.ResponseWriter, r *http.Request, projectID, proposalID string) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil || isNilIdentity(identity) {
		Unauthorized(w)
		return
	}
	if identity.Type() != "agent" {
		writeForbidden(w, "Only the proposing agent can withdraw a rule proposal")
		return
	}
	if err := s.agentStanding(ctx, identity.ID()); err != nil {
		Forbidden(w)
		return
	}

	var req RejectRuleProposalRequest
	if r.Body != nil && r.ContentLength != 0 {
		if !readTriggerRequestJSON(w, r, &req) {
			return
		}
	}

	prop, err := s.store.GetRuleProposal(ctx, proposalID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Rule proposal")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if prop.ProjectID != projectID || prop.Consumer != store.RuleProposalConsumerTrigger || prop.ProposerPrincipalID != identity.ID() {
		NotFound(w, "Rule proposal")
		return
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	var updated *store.RuleProposal
	txErr := s.store.WithTx(ctx, func(tx store.Store) error {
		trProp, transitioned, terr := tx.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusWithdrawn, store.RuleProposalTransition{
			DecidedAt: &now,
		})
		if terr != nil {
			return terr
		}
		if !transitioned {
			return errProposalNotPending
		}
		updated = trProp
		audit := newRuleProposalAudit(ctx, mutationTypeRuleProposalWithdraw, prop.ID, map[string]any{
			"proposal_id":    prop.ID,
			"project_id":     projectID,
			"consumer":       prop.Consumer,
			"verb":           prop.Verb,
			"proposer_id":    prop.ProposerPrincipalID,
			"decision":       "withdrawn",
			"reason":         req.Reason,
			"content_digest": prop.ContentDigest,
		})
		return tx.CreateMutationAudit(ctx, audit)
	})
	if txErr != nil {
		if errors.Is(txErr, errProposalNotPending) {
			writeError(w, http.StatusConflict, ErrCodeProposalNotPending, "proposal is no longer pending", nil)
			return
		}
		writeErrorFromErr(w, txErr, "")
		return
	}

	s.closeRuleProposalDecisionCard(ctx, updated, "proposal withdrawn")
	writeJSON(w, http.StatusOK, map[string]any{
		"proposal": s.buildRuleProposalView(ctx, updated),
	})
}
