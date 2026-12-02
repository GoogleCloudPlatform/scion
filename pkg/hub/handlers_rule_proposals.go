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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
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
		if s.triggerAccessDecision(ctx, projectID, ActionRead, nil).allowed ||
			s.triggerAccessDecision(ctx, projectID, ActionCreate, nil).allowed {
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
	filter := store.RuleProposalFilter{
		ProjectID: projectID,
		Consumer:  strings.TrimSpace(q.Get("consumer")),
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
	if prop.ProjectID != projectID {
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
	txAuthz := s.authzService.withStore(tx)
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
		s.closeRuleProposalDecisionCard(ctx, prop, "proposal stale (corrupt envelope)")
		writeError(w, http.StatusConflict, ErrCodeProposalStale, envErr.Error(), nil)
		return
	}

	markStaleAndWrite := func(msg string) {
		_, _, _ = s.store.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusStale, store.RuleProposalTransition{DecidedAt: &now})
		s.closeRuleProposalDecisionCard(ctx, prop, "proposal stale")
		writeError(w, http.StatusConflict, ErrCodeProposalStale, msg, nil)
	}

	// Prepare verb-specific validated state AS THE APPROVER (pre-tx).
	var (
		createdTr         *store.Trigger
		updatedTr         *store.Trigger
		updateFields      store.TriggerFieldMask
		updateNewAttr     *store.InitiatorAttribution
		updatePrevRev     int
		updateOldSourceID string
		updateOldKind     string
		updateChangesDisp bool
		enableTargetVal   bool
		project           *store.Project
	)

	project, err = s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	switch prop.Verb {
	case store.RuleProposalVerbCreate:
		var creq CreateTriggerRequest
		if err := json.Unmarshal(rawPayload, &creq); err != nil {
			ValidationError(w, "invalid stored create proposal payload: "+err.Error(), nil)
			return
		}
		tr, ok := s.validateAndBuildTriggerForCreate(w, r, project, &creq)
		if !ok {
			return
		}
		createdTr = tr

	case store.RuleProposalVerbUpdate:
		if prop.TargetID == nil || prop.BaseRevision == nil {
			markStaleAndWrite("proposal missing target or base revision")
			return
		}
		tr, gerr := s.store.GetTrigger(ctx, *prop.TargetID)
		if gerr != nil || tr == nil || tr.ProjectID != projectID {
			if gerr != nil && !errors.Is(gerr, store.ErrNotFound) && !errors.Is(gerr, store.ErrInvalidInput) {
				writeErrorFromErr(w, gerr, "")
				return
			}
			markStaleAndWrite("target trigger no longer exists; proposal marked stale")
			return
		}
		liveDigest, derr := computeTriggerTargetDigest(tr)
		if derr != nil || int64(tr.AuthorizationRevision) != *prop.BaseRevision || liveDigest != baseBinding.TargetDigest {
			markStaleAndWrite("target trigger changed since proposal was created; proposal marked stale")
			return
		}
		var ureq UpdateTriggerRequest
		if err := json.Unmarshal(rawPayload, &ureq); err != nil {
			ValidationError(w, "invalid stored update proposal payload: "+err.Error(), nil)
			return
		}
		updateOldSourceID = tr.SourceID
		updateOldKind = tr.SourceKind
		updatePrevRev = tr.AuthorizationRevision
		fields, ceiling, changesDisp, ok := s.validateAndApplyTriggerPatchAsCaller(w, r, projectID, tr, &ureq)
		if !ok {
			return
		}
		resultingRules, rErr := triggerMatchRules(*tr)
		if rErr != nil {
			writeCorruptTriggerMatchRulesError(w)
			return
		}
		attr, ok := s.reattributeTriggerRevision(w, ctx, projectID, tr, resultingRules, ceiling)
		if !ok {
			return
		}
		updatedTr = tr
		updateFields = fields
		updateNewAttr = &attr
		updateChangesDisp = changesDisp

	case store.RuleProposalVerbEnable:
		if prop.TargetID == nil || prop.BaseRevision == nil {
			markStaleAndWrite("proposal missing target or base revision")
			return
		}
		var epayload ruleProposalEnablePayload
		if err := json.Unmarshal(rawPayload, &epayload); err != nil {
			ValidationError(w, "invalid stored enable proposal payload: "+err.Error(), nil)
			return
		}
		enableTargetVal = epayload.Enabled
		tr, gerr := s.store.GetTrigger(ctx, *prop.TargetID)
		if gerr != nil || tr == nil || tr.ProjectID != projectID {
			if gerr != nil && !errors.Is(gerr, store.ErrNotFound) && !errors.Is(gerr, store.ErrInvalidInput) {
				writeErrorFromErr(w, gerr, "")
				return
			}
			markStaleAndWrite("target trigger no longer exists; proposal marked stale")
			return
		}
		liveDigest, derr := computeTriggerTargetDigest(tr)
		if derr != nil || int64(tr.AuthorizationRevision) != *prop.BaseRevision || liveDigest != baseBinding.TargetDigest {
			markStaleAndWrite("target trigger changed since proposal was created; proposal marked stale")
			return
		}
		updatePrevRev = tr.AuthorizationRevision
		if enableTargetVal {
			// Resuming a paused trigger requires full re-admission & re-attribution as approver.
			fields, ceiling, ok := s.validateAndPrepareTriggerResumeAsCaller(w, r, projectID, tr)
			if !ok {
				return
			}
			existingRules, rErr := triggerMatchRules(*tr)
			if rErr != nil {
				writeCorruptTriggerMatchRulesError(w)
				return
			}
			attr, ok := s.reattributeTriggerRevision(w, ctx, projectID, tr, existingRules, ceiling)
			if !ok {
				return
			}
			updatedTr = tr
			updateFields = fields
			updateNewAttr = &attr
			updateChangesDisp = true
		} else {
			if tr.Status != store.TriggerStatusActive {
				markStaleAndWrite("target trigger is no longer active; proposal marked stale")
				return
			}
			updatedTr = tr
		}

	case store.RuleProposalVerbDelete:
		if prop.TargetID == nil || prop.BaseRevision == nil {
			markStaleAndWrite("proposal missing target or base revision")
			return
		}
		tr, gerr := s.store.GetTrigger(ctx, *prop.TargetID)
		if gerr != nil || tr == nil || tr.ProjectID != projectID {
			if gerr != nil && !errors.Is(gerr, store.ErrNotFound) && !errors.Is(gerr, store.ErrInvalidInput) {
				writeErrorFromErr(w, gerr, "")
				return
			}
			markStaleAndWrite("target trigger no longer exists; proposal marked stale")
			return
		}
		liveDigest, derr := computeTriggerTargetDigest(tr)
		if derr != nil || int64(tr.AuthorizationRevision) != *prop.BaseRevision || liveDigest != baseBinding.TargetDigest {
			markStaleAndWrite("target trigger changed since proposal was created; proposal marked stale")
			return
		}
		updatedTr = tr

	default:
		ValidationError(w, fmt.Sprintf("unsupported proposal verb %q", prop.Verb), nil)
		return
	}

	// Test seam (nil in production) to exercise revocation between pre-check and commit.
	if s.ruleProposalApproveBeforeTxHook != nil {
		s.ruleProposalApproveBeforeTxHook(ctx)
	}

	fp := fixturePrincipalFromContext(ctx)
	approverKind := store.DelegationPrincipalUser
	approverID := userIdent.ID()
	var finalProp *store.RuleProposal

	txErr := s.store.WithTx(ctx, func(tx store.Store) error {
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

		// 3. Lock trigger quota and apply the stored bytes with base_revision + projection digest check.
		if lerr := tx.LockTriggerQuota(ctx, projectID); lerr != nil {
			return lerr
		}

		var auditTargetID string
		switch prop.Verb {
		case store.RuleProposalVerbCreate:
			if createdTr.SourceKind == store.TriggerSourceKindWebhook {
				if verr := verifyActiveWebhookSourceInTx(ctx, tx, projectID, createdTr.SourceID, actionsRequireReplayProtection(createdTr.Actions)); verr != nil {
					return verr
				}
			}
			if serr := stampTrigger(ctx, tx, createdTr, fp); serr != nil {
				return serr
			}
			projCount, cerr := tx.CountTriggers(ctx, store.TriggerFilter{ProjectID: projectID})
			if cerr != nil {
				return cerr
			}
			if projCount >= store.MaxTriggersPerProject {
				return errTriggerProjectLimitExceeded
			}
			srcCount, cerr := tx.CountTriggers(ctx, store.TriggerFilter{
				ProjectID:  projectID,
				SourceKind: createdTr.SourceKind,
				SourceID:   createdTr.SourceID,
				Status:     store.TriggerStatusActive,
			})
			if cerr != nil {
				return cerr
			}
			if srcCount >= store.MaxActiveTriggersPerSource {
				return errTriggerSourceLimitExceeded
			}
			if actionsHasType(createdTr.Actions, store.TriggerActionExec) {
				if capErr := checkTriggerExecCapsInTx(ctx, tx, projectID, createdTr.Actions, ""); capErr != nil {
					return capErr
				}
			}
			if cerr := tx.CreateTrigger(ctx, createdTr); cerr != nil {
				return cerr
			}
			auditTargetID = createdTr.ID

		case store.RuleProposalVerbUpdate:
			curTr, gerr := tx.GetTrigger(ctx, *prop.TargetID)
			if gerr != nil {
				if errors.Is(gerr, store.ErrNotFound) {
					return errProposalStale
				}
				return gerr
			}
			if curTr.ProjectID != projectID || int64(curTr.AuthorizationRevision) != *prop.BaseRevision {
				return errProposalStale
			}
			liveDigest, derr := computeTriggerTargetDigest(curTr)
			if derr != nil || liveDigest != baseBinding.TargetDigest {
				return errProposalStale
			}
			if updateChangesDisp {
				if updatedTr.SourceKind == store.TriggerSourceKindWebhook {
					if verr := verifyActiveWebhookSourceInTx(ctx, tx, projectID, updatedTr.SourceID, actionsRequireReplayProtection(updatedTr.Actions)); verr != nil {
						return verr
					}
				}
				if updatedTr.Status == store.TriggerStatusActive && (updatedTr.SourceID != updateOldSourceID || updatedTr.SourceKind != updateOldKind) {
					srcCount, cerr := tx.CountTriggers(ctx, store.TriggerFilter{
						ProjectID:  projectID,
						SourceKind: updatedTr.SourceKind,
						SourceID:   updatedTr.SourceID,
						Status:     store.TriggerStatusActive,
					})
					if cerr != nil {
						return cerr
					}
					if srcCount >= store.MaxActiveTriggersPerSource {
						return errTriggerSourceLimitExceeded
					}
				}
				if updatedTr.Status == store.TriggerStatusActive && actionsHasType(updatedTr.Actions, store.TriggerActionExec) {
					if capErr := checkTriggerExecCapsInTx(ctx, tx, projectID, updatedTr.Actions, updatedTr.ID); capErr != nil {
						return capErr
					}
				}
			}
			if uerr := tx.UpdateTrigger(ctx, updatedTr, updateFields, int(*prop.BaseRevision), true, updateNewAttr); uerr != nil {
				if errors.Is(uerr, store.ErrRevisionConflict) {
					return errProposalStale
				}
				return uerr
			}
			auditTargetID = updatedTr.ID

		case store.RuleProposalVerbEnable:
			curTr, gerr := tx.GetTrigger(ctx, *prop.TargetID)
			if gerr != nil {
				if errors.Is(gerr, store.ErrNotFound) {
					return errProposalStale
				}
				return gerr
			}
			if curTr.ProjectID != projectID || int64(curTr.AuthorizationRevision) != *prop.BaseRevision {
				return errProposalStale
			}
			liveDigest, derr := computeTriggerTargetDigest(curTr)
			if derr != nil || liveDigest != baseBinding.TargetDigest {
				return errProposalStale
			}
			if enableTargetVal {
				if updatedTr.SourceKind == store.TriggerSourceKindWebhook {
					if verr := verifyActiveWebhookSourceInTx(ctx, tx, projectID, updatedTr.SourceID, actionsRequireReplayProtection(updatedTr.Actions)); verr != nil {
						return verr
					}
				}
				srcCount, cerr := tx.CountTriggers(ctx, store.TriggerFilter{
					ProjectID:  projectID,
					SourceKind: updatedTr.SourceKind,
					SourceID:   updatedTr.SourceID,
					Status:     store.TriggerStatusActive,
				})
				if cerr != nil {
					return cerr
				}
				if srcCount >= store.MaxActiveTriggersPerSource {
					return errTriggerSourceLimitExceeded
				}
				if actionsHasType(updatedTr.Actions, store.TriggerActionExec) {
					if capErr := checkTriggerExecCapsInTx(ctx, tx, projectID, updatedTr.Actions, updatedTr.ID); capErr != nil {
						return capErr
					}
				}
				if uerr := tx.UpdateTrigger(ctx, updatedTr, updateFields, int(*prop.BaseRevision), true, updateNewAttr); uerr != nil {
					if errors.Is(uerr, store.ErrRevisionConflict) {
						return errProposalStale
					}
					return uerr
				}
			} else {
				if uerr := tx.UpdateTriggerStatus(ctx, curTr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonNone); uerr != nil {
					return uerr
				}
				updatedTr.Status = store.TriggerStatusPaused
				updatedTr.StatusReason = store.TriggerStatusReasonNone
			}
			auditTargetID = curTr.ID

		case store.RuleProposalVerbDelete:
			curTr, gerr := tx.GetTrigger(ctx, *prop.TargetID)
			if gerr != nil {
				if errors.Is(gerr, store.ErrNotFound) {
					return errProposalStale
				}
				return gerr
			}
			if curTr.ProjectID != projectID || int64(curTr.AuthorizationRevision) != *prop.BaseRevision {
				return errProposalStale
			}
			liveDigest, derr := computeTriggerTargetDigest(curTr)
			if derr != nil || liveDigest != baseBinding.TargetDigest {
				return errProposalStale
			}
			if derr := tx.DeleteTrigger(ctx, curTr.ID); derr != nil {
				return derr
			}
			auditTargetID = curTr.ID
		}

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
	})

	if txErr != nil {
		if writeFixtureRootError(w, txErr) {
			return
		}
		switch {
		case errors.Is(txErr, errApproverPermissionRevoked):
			writeForbidden(w, "Approver no longer holds required trigger permissions in this project")
		case errors.Is(txErr, errProposalStale):
			markStaleAndWrite("proposal is stale due to target or content drift")
		case errors.Is(txErr, errProposalExpired):
			_, _, _ = s.store.TransitionRuleProposalStatus(ctx, prop.ID, store.RuleProposalStatusPending, store.RuleProposalStatusExpired, store.RuleProposalTransition{DecidedAt: &now})
			s.closeRuleProposalDecisionCard(ctx, prop, "proposal expired")
			writeError(w, http.StatusConflict, ErrCodeProposalExpired, "proposal has expired and cannot be approved", nil)
		case errors.Is(txErr, errProposalNotPending):
			writeError(w, http.StatusConflict, ErrCodeProposalNotPending, "proposal was already decided concurrently", nil)
		case errors.Is(txErr, errTriggerWebhookSourceNotFound):
			writeWebhookEndpointNotFound(w)
		case errors.Is(txErr, errTriggerSourceNotReplayProtected):
			writeError(w, http.StatusBadRequest, "source_not_replay_protected",
				"dispatch_agent triggers require a replay-protected source", nil)
		case errors.Is(txErr, errTriggerProjectLimitExceeded):
			writeError(w, http.StatusConflict, ErrCodeLimitExceeded,
				fmt.Sprintf("project has reached the maximum of %d triggers", store.MaxTriggersPerProject), nil)
		case errors.Is(txErr, errTriggerSourceLimitExceeded):
			writeError(w, http.StatusConflict, ErrCodeLimitExceeded,
				triggerSourceLimitMessage(store.TriggerSourceKindWebhook), nil)
		case errors.Is(txErr, errTriggerExecProjectCapExceeded):
			writeError(w, http.StatusConflict, ErrCodeLimitExceeded,
				fmt.Sprintf("project has reached the maximum of %d active exec triggers", triggerExecMaxActivePerProject), nil)
		case errors.Is(txErr, errTriggerExecTargetCapExceeded):
			writeError(w, http.StatusConflict, ErrCodeLimitExceeded,
				fmt.Sprintf("target agent has reached the maximum of %d active exec triggers", triggerExecMaxActivePerTarget), nil)
		case errors.Is(txErr, store.ErrAlreadyExists):
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"a trigger with this name already exists in this project", nil)
		default:
			writeErrorFromErr(w, txErr, "")
		}
		return
	}

	// Post-commit cache invalidation & decision card closure.
	if prop.Verb == store.RuleProposalVerbUpdate || prop.Verb == store.RuleProposalVerbEnable {
		if updateChangesDisp && updatedTr != nil {
			s.invalidateTriggerRuleCache(projectID, updatedTr.ID, int64(updatePrevRev))
		}
	} else if prop.Verb == store.RuleProposalVerbDelete && prop.TargetID != nil {
		s.invalidateTriggerRuleCache(projectID, *prop.TargetID, 0)
	}
	s.closeRuleProposalDecisionCard(ctx, finalProp, "proposal approved")

	resp := ApproveRuleProposalResponse{
		Proposal: s.buildRuleProposalView(ctx, finalProp),
	}
	if createdTr != nil {
		trResp := buildTriggerResponse(s.newExecRevealer(ctx), *createdTr)
		resp.Trigger = &trResp
	} else if updatedTr != nil && prop.Verb != store.RuleProposalVerbDelete {
		trResp := buildTriggerResponse(s.newExecRevealer(ctx), *updatedTr)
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
	if prop.ProjectID != projectID {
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
	if prop.ProjectID != projectID || prop.ProposerPrincipalID != identity.ID() {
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

// validateAndBuildTriggerForCreate runs the full trigger create validation and
// authorization pipeline under the caller in r.Context() (used by both
// createTrigger and approveRuleProposalCore).
func (s *Server) validateAndBuildTriggerForCreate(w http.ResponseWriter, r *http.Request, project *store.Project, req *CreateTriggerRequest) (*store.Trigger, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return nil, false
	}
	projectID := project.ID

	name, err := validateTriggerName(req.Name)
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return nil, false
	}
	if err := validateTriggerResourceDescription(req.Description, maxTriggerDescriptionLen); err != nil {
		ValidationError(w, err.Error(), nil)
		return nil, false
	}

	sourceKind := strings.TrimSpace(req.Source.Kind)
	sourcePolicy, ok := trigger.LookupSourceKind(sourceKind)
	if !ok || !sourcePolicy.AuthoringSupported {
		unsupportedTriggerSourceKindError(w, sourceKind)
		return nil, false
	}
	if !s.sourceKindPolicyEnabled(ctx, sourcePolicy) {
		writeError(w, http.StatusBadRequest, ErrCodeExperimentDisabled,
			sourcePolicy.ExperimentDisabledMessage(sourceKind), nil)
		return nil, false
	}
	if reg, hasReg := LookupTriggerSourceHub(sourceKind); hasReg && reg.Authoring != nil && reg.Authoring.ValidateCreate != nil {
		if !reg.Authoring.ValidateCreate(w, r, s, req.Source.ID) {
			return nil, false
		}
	}

	defaultTypes := sourceKind == store.TriggerSourceKindWebhook
	explicitMatchDialect := req.Match != nil && req.Match.Rules == nil && strings.TrimSpace(req.Match.Dialect) != ""
	matchTypes, matchRules, ok := s.writeAndValidateTriggerMatch(w, ctx, projectID, req.Match, triggerMatchValidationOpts{
		defaultTypes:          defaultTypes,
		explicitScalarDialect: explicitMatchDialect,
	})
	if !ok {
		return nil, false
	}
	var matchForm string
	if req.Match != nil && len(req.Match.Form) > 0 {
		matchForm, err = validateTriggerMatchForm(req.Match.Form)
		if err != nil {
			ValidationError(w, err.Error(), nil)
			return nil, false
		}
	}
	explicitSubjectDialect := req.Subject != nil && strings.TrimSpace(req.Subject.Dialect) != ""
	subjectDialect, subjectRule, subjectMode, coalesceSeconds, ok := s.writeAndValidateTriggerSubject(w, ctx, req.Subject, explicitSubjectDialect)
	if !ok {
		return nil, false
	}

	var resolvedSourceID string
	var ep *store.WebhookEndpoint
	if sourceKind == store.TriggerSourceKindWebhook {
		ep, ok = s.resolveTriggerWebhookSource(w, r, projectID, req.Source.ID)
		if !ok {
			return nil, false
		}
		resolvedSourceID = ep.ID
	} else {
		reg, hasReg := LookupTriggerSourceHub(sourceKind)
		if !hasReg || reg.Authoring == nil || reg.Authoring.AuthorizeCreate == nil {
			slog.ErrorContext(ctx, "trigger source kind missing required AuthorizeCreate hook", "source_kind", sourceKind)
			InternalError(w)
			return nil, false
		}
		resolvedSourceID, ok = reg.Authoring.AuthorizeCreate(w, r, s, project, req.Source.ID)
		if !ok {
			return nil, false
		}
	}

	ceiling, prov, ok := s.triggerRevisionAuthorityCeiling(w, r, projectID, ActionCreate)
	if !ok {
		return nil, false
	}

	var scalarAction *TriggerActionSpec
	if !isZeroTriggerActionSpec(req.Action) {
		scalarAction = &req.Action
	}
	actionSpecs, _, ok := resolveRequestTriggerActions(w, scalarAction, req.Actions, true)
	if !ok {
		return nil, false
	}
	if !authorizeTriggerReuseSubject(w, subjectMode, actionSpecsHasType(actionSpecs, store.TriggerActionDispatchAgent), ceiling, prov) {
		return nil, false
	}
	actions, _, ok := s.authorizeTriggerActionSpecs(w, r, projectID, "", sourceKind, ep, matchTypes, subjectMode, actionSpecs, ceiling, prov)
	if !ok {
		return nil, false
	}
	if err := validateTriggerLimits(actionsHasType(actions, store.TriggerActionDispatchAgent), req.MaxFiresPerMinute, req.MaxConcurrentDispatches); err != nil {
		ValidationError(w, err.Error(), nil)
		return nil, false
	}
	notifyPolicy, ok := s.authorizeTriggerNotifyAuthoring(w, r, projectID, sourceKind, req.Notify)
	if !ok {
		return nil, false
	}

	return &store.Trigger{
		ID:                      api.NewUUID(),
		ProjectID:               projectID,
		Name:                    name,
		Description:             req.Description,
		SourceKind:              sourceKind,
		SourceID:                resolvedSourceID,
		MatchTypes:              matchTypes,
		MatchRules:              matchRules,
		MatchForm:               matchForm,
		Actions:                 actions,
		SubjectDialect:          subjectDialect,
		SubjectRule:             subjectRule,
		SubjectMode:             subjectMode,
		CoalesceWindowSeconds:   coalesceSeconds,
		MaxFiresPerMinute:       req.MaxFiresPerMinute,
		MaxConcurrentDispatches: req.MaxConcurrentDispatches,
		Notify:                  notifyPolicy,
		Status:                  store.TriggerStatusActive,
		CreatedBy:               identity.ID(),
		InitiatorAttribution:    newInitiatorAttribution(ctx),
		AuthorityCeiling:        ceiling,
	}, true
}

// validateAndApplyTriggerPatchAsCaller validates and applies req onto tr under
// the caller in r.Context() (used by approveRuleProposalCore for update verbs).
func (s *Server) validateAndApplyTriggerPatchAsCaller(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	req *UpdateTriggerRequest,
) (store.TriggerFieldMask, store.EffectCeiling, bool, bool) {
	ctx := r.Context()
	oldSourceKind := tr.SourceKind
	oldActions, oldActionsErr := triggerActions(*tr)

	var fields store.TriggerFieldMask
	changesFutureDispatch := false
	var resolvedEP *store.WebhookEndpoint

	if req.Name != nil {
		name, err := validateTriggerName(*req.Name)
		if err != nil {
			ValidationError(w, err.Error(), nil)
			return fields, store.EffectCeiling{}, false, false
		}
		tr.Name = name
		fields.Name = true
	}
	if req.Description != nil {
		if err := validateTriggerResourceDescription(*req.Description, maxTriggerDescriptionLen); err != nil {
			ValidationError(w, err.Error(), nil)
			return fields, store.EffectCeiling{}, false, false
		}
		tr.Description = *req.Description
		fields.Description = true
	}
	if req.Source != nil {
		sourceKind := strings.TrimSpace(req.Source.Kind)
		if sourceKind == store.TriggerSourceKindWebhook {
			ep, ok := s.resolveTriggerWebhookSource(w, r, projectID, req.Source.ID)
			if !ok {
				return fields, store.EffectCeiling{}, false, false
			}
			resolvedEP = ep
			tr.SourceKind = store.TriggerSourceKindWebhook
			tr.SourceID = ep.ID
		} else {
			sourcePolicy, ok := trigger.LookupSourceKind(sourceKind)
			if !ok || !sourcePolicy.AuthoringSupported {
				unsupportedTriggerSourceKindError(w, sourceKind)
				return fields, store.EffectCeiling{}, false, false
			}
			if !s.sourceKindPolicyEnabled(ctx, sourcePolicy) {
				writeError(w, http.StatusBadRequest, ErrCodeExperimentDisabled,
					sourcePolicy.ExperimentDisabledMessage(sourceKind), nil)
				return fields, store.EffectCeiling{}, false, false
			}
			matchTypesProvided := req.Match != nil && req.Match.Types != nil && len(*req.Match.Types) > 0
			reg, hasReg := LookupTriggerSourceHub(sourceKind)
			if !hasReg || reg.Authoring == nil || reg.Authoring.ValidateAndAuthorizeUpdate == nil {
				InternalError(w)
				return fields, store.EffectCeiling{}, false, false
			}
			resolvedSourceID, ok := reg.Authoring.ValidateAndAuthorizeUpdate(w, r, s, projectID, oldSourceKind, req.Source.ID, matchTypesProvided)
			if !ok {
				return fields, store.EffectCeiling{}, false, false
			}
			tr.SourceKind = sourceKind
			tr.SourceID = resolvedSourceID
		}
		fields.SourceKind = true
		fields.SourceID = true
		changesFutureDispatch = true
	}
	if req.Match != nil {
		var patchDialect, patchExpr string
		if req.Match.Dialect != nil {
			patchDialect = *req.Match.Dialect
		}
		if req.Match.Expr != nil {
			patchExpr = *req.Match.Expr
		}
		if req.Match.Rules != nil && hasAmbiguousScalarWithRules(patchDialect, patchExpr) {
			writeAmbiguousTriggerMatchError(w)
			return fields, store.EffectCeiling{}, false, false
		}
		existingRules, existingRulesErr := triggerMatchRules(*tr)
		merged := TriggerMatchSpec{Types: tr.MatchTypes}
		if req.Match.Types != nil {
			if len(*req.Match.Types) == 0 {
				ValidationError(w, "match.types must contain at least 1 entry", nil)
				return fields, store.EffectCeiling{}, false, false
			}
			merged.Types = *req.Match.Types
			fields.MatchTypes = true
		}
		explicitMatchDialect := false
		updatingRules := false
		switch {
		case req.Match.Rules != nil:
			merged.Rules = *req.Match.Rules
			updatingRules = true
		case req.Match.Expr != nil || strings.TrimSpace(patchDialect) != "":
			updatingRules = true
			if existingRulesErr != nil {
				if req.Match.Expr == nil {
					writeCorruptTriggerMatchRulesError(w)
					return fields, store.EffectCeiling{}, false, false
				}
			} else if len(existingRules) == 1 {
				merged.Dialect = existingRules[0].Dialect
				merged.Expr = existingRules[0].Expr
			}
			if req.Match.Dialect != nil {
				merged.Dialect = *req.Match.Dialect
				explicitMatchDialect = strings.TrimSpace(*req.Match.Dialect) != ""
			}
			if req.Match.Expr != nil {
				merged.Expr = *req.Match.Expr
			}
		default:
			if existingRulesErr != nil {
				writeCorruptTriggerMatchRulesError(w)
				return fields, store.EffectCeiling{}, false, false
			}
			merged.Rules = triggerRulesToSpecs(existingRules)
		}
		matchTypes, matchRules, ok := s.writeAndValidateTriggerMatch(w, ctx, projectID, &merged, triggerMatchValidationOpts{
			explicitScalarDialect:    explicitMatchDialect,
			allowStoredAdmissionSkip: true,
			storedRules:              existingRules,
		})
		if !ok {
			return fields, store.EffectCeiling{}, false, false
		}
		tr.MatchTypes = matchTypes
		if updatingRules {
			tr.MatchRules = matchRules
			tr.MatchRulesCorrupt = false
			tr.MatchDialect = ""
			tr.MatchRule = ""
			fields.MatchRules = true
			fields.MatchDialect = true
			fields.MatchRule = true
		}
		if req.Match.Form.Set {
			validatedForm, fErr := validateTriggerMatchForm(req.Match.Form.Raw)
			if fErr != nil {
				ValidationError(w, fErr.Error(), nil)
				return fields, store.EffectCeiling{}, false, false
			}
			tr.MatchForm = validatedForm
			fields.MatchForm = true
		} else if updatingRules || fields.MatchTypes {
			tr.MatchForm = ""
			fields.MatchForm = true
		}
		if fields.MatchTypes || fields.MatchRules {
			changesFutureDispatch = true
		}
	}
	if req.Subject != nil {
		merged := TriggerSubjectSpec{
			Dialect:        tr.SubjectDialect,
			Expr:           tr.SubjectRule,
			Mode:           tr.SubjectMode,
			CoalesceWindow: formatTriggerCoalesceWindow(tr.CoalesceWindowSeconds),
		}
		if req.Subject.Dialect != nil {
			merged.Dialect = *req.Subject.Dialect
			fields.SubjectDialect = true
		}
		if req.Subject.Expr != nil {
			merged.Expr = *req.Subject.Expr
			fields.SubjectRule = true
		}
		if req.Subject.Mode != nil {
			merged.Mode = *req.Subject.Mode
			fields.SubjectMode = true
		}
		if req.Subject.CoalesceWindow != nil {
			merged.CoalesceWindow = *req.Subject.CoalesceWindow
			fields.CoalesceWindowSeconds = true
		}
		explicitSubjectDialect := req.Subject.Dialect != nil && strings.TrimSpace(*req.Subject.Dialect) != ""
		subjectDialect, subjectRule, subjectMode, coalesceSeconds, ok := s.writeAndValidateTriggerSubject(w, ctx, &merged, explicitSubjectDialect)
		if !ok {
			return fields, store.EffectCeiling{}, false, false
		}
		tr.SubjectDialect = subjectDialect
		tr.SubjectRule = subjectRule
		tr.SubjectMode = subjectMode
		tr.CoalesceWindowSeconds = coalesceSeconds
		if fields.SubjectDialect || fields.SubjectRule || fields.SubjectMode || fields.CoalesceWindowSeconds {
			changesFutureDispatch = true
		}
	}
	reqActionSpecs, updatingActions, ok := resolveRequestTriggerActions(w, req.Action, req.Actions, false)
	if !ok {
		return fields, store.EffectCeiling{}, false, false
	}
	if updatingActions {
		fields.Actions = true
		fields.ActionType = true
		fields.ActionPayload = true
		changesFutureDispatch = true
	}
	if req.MaxFiresPerMinute != nil {
		tr.MaxFiresPerMinute = *req.MaxFiresPerMinute
		fields.MaxFiresPerMinute = true
	}
	if req.MaxConcurrentDispatches != nil {
		tr.MaxConcurrentDispatches = *req.MaxConcurrentDispatches
		fields.MaxConcurrentDispatches = true
	}
	if fields.MaxFiresPerMinute || fields.MaxConcurrentDispatches || updatingActions {
		hasDispatch := false
		if updatingActions {
			hasDispatch = actionSpecsHasType(reqActionSpecs, store.TriggerActionDispatchAgent)
		} else if oldActionsErr == nil {
			hasDispatch = actionsHasType(oldActions, store.TriggerActionDispatchAgent)
		}
		if err := validateTriggerLimits(hasDispatch, tr.MaxFiresPerMinute, tr.MaxConcurrentDispatches); err != nil {
			ValidationError(w, err.Error(), nil)
			return fields, store.EffectCeiling{}, false, false
		}
	}
	var mergedNotifySpec *TriggerNotifySpec
	if req.Notify != nil {
		merged := &TriggerNotifySpec{}
		if tr.Notify != nil {
			merged.OnOutcomes = append([]string(nil), tr.Notify.OnOutcomes...)
			if tr.Notify.UserNotice != nil {
				v := *tr.Notify.UserNotice
				merged.UserNotice = &v
			}
			merged.AgentID = tr.Notify.AgentID
			merged.AgentName = tr.Notify.AgentName
		}
		if req.Notify.OnOutcomes != nil {
			merged.OnOutcomes = append([]string(nil), (*req.Notify.OnOutcomes)...)
		}
		if req.Notify.UserNotice != nil {
			v := *req.Notify.UserNotice
			merged.UserNotice = &v
		}
		if req.Notify.AgentID != nil || req.Notify.AgentName != nil {
			var newID, newName string
			if req.Notify.AgentID != nil {
				newID = strings.TrimSpace(*req.Notify.AgentID)
			}
			if req.Notify.AgentName != nil {
				newName = strings.TrimSpace(*req.Notify.AgentName)
			}
			merged.AgentID = newID
			merged.AgentName = newName
		}
		mergedNotifySpec = merged
		fields.Notify = true
		changesFutureDispatch = true
	}

	// Approver always becomes the recorded principal on approved updates.
	ceiling, prov, ok := s.triggerRevisionAuthorityCeiling(w, r, projectID, ActionUpdate)
	if !ok {
		return fields, store.EffectCeiling{}, false, false
	}
	if changesFutureDispatch {
		if req.Source == nil {
			if tr.SourceKind == store.TriggerSourceKindWebhook {
				ep, ok := s.resolveTriggerWebhookSource(w, r, projectID, tr.SourceID)
				if !ok {
					return fields, store.EffectCeiling{}, false, false
				}
				resolvedEP = ep
			} else {
				reg, hasReg := LookupTriggerSourceHub(tr.SourceKind)
				if !hasReg || reg.Authoring == nil || reg.Authoring.ReauthorizeStored == nil {
					InternalError(w)
					return fields, store.EffectCeiling{}, false, false
				}
				if !reg.Authoring.ReauthorizeStored(w, r, s, projectID, tr) {
					return fields, store.EffectCeiling{}, false, false
				}
			}
		}
		if req.Match == nil {
			existingRules, rErr := triggerMatchRules(*tr)
			if rErr != nil {
				writeCorruptTriggerMatchRulesError(w)
				return fields, store.EffectCeiling{}, false, false
			}
			if _, _, ok := s.writeAndValidateTriggerMatch(w, ctx, projectID, &TriggerMatchSpec{
				Types: tr.MatchTypes,
				Rules: triggerRulesToSpecs(existingRules),
			}, triggerMatchValidationOpts{
				allowStoredAdmissionSkip: true,
				storedRules:              existingRules,
			}); !ok {
				return fields, store.EffectCeiling{}, false, false
			}
		}
		if req.Subject == nil {
			if _, _, _, _, ok := s.writeAndValidateTriggerSubject(w, ctx, &TriggerSubjectSpec{
				Dialect:        tr.SubjectDialect,
				Expr:           tr.SubjectRule,
				Mode:           tr.SubjectMode,
				CoalesceWindow: formatTriggerCoalesceWindow(tr.CoalesceWindowSeconds),
			}, false); !ok {
				return fields, store.EffectCeiling{}, false, false
			}
		}
		hasDispatchAgent := actionsHasType(oldActions, store.TriggerActionDispatchAgent)
		if updatingActions {
			hasDispatchAgent = actionSpecsHasType(reqActionSpecs, store.TriggerActionDispatchAgent)
		}
		if !authorizeTriggerReuseSubject(w, tr.SubjectMode, hasDispatchAgent, ceiling, prov) {
			return fields, store.EffectCeiling{}, false, false
		}
		if updatingActions {
			var prevActions []store.TriggerAction
			if oldActionsErr == nil {
				prevActions = oldActions
			}
			newActions, _, ok := s.authorizeTriggerActionSpecs(w, r, projectID, oldSourceKind, tr.SourceKind, resolvedEP, tr.MatchTypes, tr.SubjectMode, reqActionSpecs, ceiling, prov, prevActions...)
			if !ok {
				return fields, store.EffectCeiling{}, false, false
			}
			tr.Actions = newActions
			tr.ActionsCorrupt = false
			tr.ActionType = ""
			tr.ActionPayload = ""
		} else if oldActionsErr == nil {
			normalizedActions, _, ok := s.authorizeStoredTriggerActions(w, r, projectID, oldSourceKind, tr.SourceKind, resolvedEP, tr.MatchTypes, tr.SubjectMode, oldActions, ceiling, prov)
			if !ok {
				return fields, store.EffectCeiling{}, false, false
			}
			tr.Actions = normalizedActions
			tr.ActionsCorrupt = false
			tr.ActionType = ""
			tr.ActionPayload = ""
			fields.Actions = true
			fields.ActionType = true
			fields.ActionPayload = true
		}
		if mergedNotifySpec != nil {
			normalizedNotify, ok := s.authorizeTriggerNotifyAuthoring(w, r, projectID, tr.SourceKind, mergedNotifySpec)
			if !ok {
				return fields, store.EffectCeiling{}, false, false
			}
			tr.Notify = normalizedNotify
		}
	}

	return fields, ceiling, changesFutureDispatch, true
}

// validateAndPrepareTriggerResumeAsCaller runs full resume re-admission under
// the approver in r.Context(); caller re-attributes via reattributeTriggerRevision.
func (s *Server) validateAndPrepareTriggerResumeAsCaller(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
) (store.TriggerFieldMask, store.EffectCeiling, bool) {
	ctx := r.Context()
	var fields store.TriggerFieldMask
	if tr.Status != store.TriggerStatusPaused {
		ValidationError(w, "only paused triggers can be resumed", nil)
		return fields, store.EffectCeiling{}, false
	}
	var ep *store.WebhookEndpoint
	if tr.SourceKind == store.TriggerSourceKindWebhook {
		var ok bool
		ep, ok = s.resolveTriggerWebhookSource(w, r, projectID, tr.SourceID)
		if !ok {
			return fields, store.EffectCeiling{}, false
		}
	} else {
		reg, hasReg := LookupTriggerSourceHub(tr.SourceKind)
		if !hasReg || reg.Authoring == nil || reg.Authoring.AuthorizeResume == nil {
			InternalError(w)
			return fields, store.EffectCeiling{}, false
		}
		if !reg.Authoring.AuthorizeResume(w, r, s, projectID, tr) {
			return fields, store.EffectCeiling{}, false
		}
	}
	existingRules, rErr := triggerMatchRules(*tr)
	if rErr != nil {
		writeCorruptTriggerMatchRulesError(w)
		return fields, store.EffectCeiling{}, false
	}
	if _, _, ok := s.writeAndValidateTriggerMatch(w, ctx, projectID, &TriggerMatchSpec{
		Types: tr.MatchTypes,
		Rules: triggerRulesToSpecs(existingRules),
	}, triggerMatchValidationOpts{}); !ok {
		return fields, store.EffectCeiling{}, false
	}
	if _, _, _, _, ok := s.writeAndValidateTriggerSubject(w, ctx, &TriggerSubjectSpec{
		Dialect:        tr.SubjectDialect,
		Expr:           tr.SubjectRule,
		Mode:           tr.SubjectMode,
		CoalesceWindow: formatTriggerCoalesceWindow(tr.CoalesceWindowSeconds),
	}, false); !ok {
		return fields, store.EffectCeiling{}, false
	}
	ceiling, prov, ok := s.triggerRevisionAuthorityCeiling(w, r, projectID, ActionUpdate)
	if !ok {
		return fields, store.EffectCeiling{}, false
	}
	storedActions, actErr := triggerActions(*tr)
	if actErr != nil {
		writeCorruptTriggerActionsError(w)
		return fields, store.EffectCeiling{}, false
	}
	if !authorizeTriggerReuseSubject(w, tr.SubjectMode, actionsHasType(storedActions, store.TriggerActionDispatchAgent), ceiling, prov) {
		return fields, store.EffectCeiling{}, false
	}
	normalizedActions, _, ok := s.authorizeStoredTriggerActions(w, r, projectID, tr.SourceKind, tr.SourceKind, ep, tr.MatchTypes, tr.SubjectMode, storedActions, ceiling, prov)
	if !ok {
		return fields, store.EffectCeiling{}, false
	}
	fields = store.TriggerFieldMask{Status: true, Actions: true, ActionType: true, ActionPayload: true}
	if tr.Notify != nil && (tr.Notify.AgentID != "" || tr.Notify.AgentName != "") {
		storedSpec := &TriggerNotifySpec{
			OnOutcomes: tr.Notify.OnOutcomes,
			UserNotice: tr.Notify.UserNotice,
			AgentID:    tr.Notify.AgentID,
			AgentName:  tr.Notify.AgentName,
		}
		normalizedNotify, ok := s.authorizeTriggerNotifyAuthoring(w, r, projectID, tr.SourceKind, storedSpec)
		if !ok {
			return fields, store.EffectCeiling{}, false
		}
		tr.Notify = normalizedNotify
		fields.Notify = true
	}
	tr.Status = store.TriggerStatusActive
	tr.StatusReason = store.TriggerStatusReasonNone
	tr.Actions = normalizedActions
	tr.ActionsCorrupt = false
	tr.ActionType = ""
	tr.ActionPayload = ""
	return fields, ceiling, true
}
