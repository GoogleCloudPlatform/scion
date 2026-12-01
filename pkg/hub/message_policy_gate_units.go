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
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// originPolicyEvalInput is the unified input for origin-mode message policy
// evaluation across E1/E2 (H2), E3a, E3b, and E3c.
type originPolicyEvalInput struct {
	sendID                 string
	sender                 *store.Agent
	senderIdent            Identity
	requireActorCrossCheck bool
	originSnap             h2FactSnapshot
	copyTargets            []resolvedCopyTarget
	copyBody               string
	copyAttachmentCount    int
	copyUrgent             bool
	preloadedHumans        []chatMemberEntry
	humansLoaded           bool
}

// originPolicyRejection carries the structured HTTP 422 (or 499/5xx) refusal
// when an origin send is rejected by the message policy gate.
type originPolicyRejection struct {
	httpStatus int
	code       string
	message    string
	details    map[string]interface{}
	storeErr   error
}

func (r *originPolicyRejection) writeHTTP(w http.ResponseWriter) {
	if r == nil {
		return
	}
	if r.storeErr != nil {
		writeErrorFromErr(w, r.storeErr, "")
		return
	}
	writeError(w, r.httpStatus, r.code, r.message, r.details)
}

func (r *originPolicyRejection) toAgentDMError() *AgentDMError {
	if r == nil {
		return nil
	}
	if r.storeErr != nil {
		return &AgentDMError{
			Code:       ErrCodeInternalError,
			Message:    "failed to evaluate message policies",
			HTTPStatus: http.StatusInternalServerError,
		}
	}
	return &AgentDMError{
		Code:       r.code,
		Message:    r.message,
		HTTPStatus: r.httpStatus,
		Details:    r.details,
	}
}

type policyEvalUnit struct {
	isOrigin               bool
	SelfDelivery           bool
	snap                   h2FactSnapshot
	facts                  messagepolicy.Facts
	act                    messagepolicy.Activation
	hasFacts               bool
	hasUnmentioned         bool
	factsUnavailable       bool
	unmentionedUnavailable bool
}

// isOriginSelfDelivery classifies an agent-DM origin unit as self-delivery
// strictly from server-derived identity (authenticated non-delegated agent
// principal matching the resolved target agent ID; CLI-SH §3.7,
// ptone/scion#9950). It never reads message body, attributes, thread_id, or
// conversation_ref.
func isOriginSelfDelivery(senderIdent Identity, recipientAgentID string) bool {
	if senderIdent == nil || recipientAgentID == "" {
		return false
	}
	delegated := isDelegatedAgentIdentity(senderIdent)
	var senderRef messaging.PrincipalRef
	switch id := senderIdent.(type) {
	case AgentIdentity:
		senderRef = messaging.AgentPrincipalRef(id.ID())
	case *DelegatedAgentIdentity:
		senderRef = messaging.AgentPrincipalRef(id.ID())
	default:
		return false
	}
	return messaging.IsSelfDelivery(senderRef, messaging.AgentPrincipalRef(recipientAgentID), delegated)
}

type matchedPolicyUnits struct {
	policy   store.MessagePolicy
	unitIdxs []int
}

type unitPolicyEvalRow struct {
	policy         *store.MessagePolicy
	unitIdx        int
	snap           h2FactSnapshot
	classification messagepolicy.Classification
	outcome        string
	elapsed        time.Duration
}

// verifySenderAuthorityCrossCheck enforces D5: the eval/credential project is
// always the sender's store project, cross-checked that the store agent record
// matches the authenticated or delegated actor ID (never the delegated issuer).
// A conflicting token project claim never overrides the stored agent's
// ProjectID (O1). Missing/unresolvable sender or invalid actor fails closed.
func verifySenderAuthorityCrossCheck(sender *store.Agent, senderIdent Identity) (string, error) {
	if sender == nil || sender.ID == "" || sender.ProjectID == "" {
		return "", errors.New("message policy gate: missing sender agent or sender project")
	}
	if senderIdent == nil {
		return "", errors.New("message policy gate: missing sender identity")
	}
	switch senderIdent.(type) {
	case AgentIdentity, *DelegatedAgentIdentity:
	default:
		return "", errors.New("message policy gate: invalid non-agent actor identity")
	}
	if sender.ID != senderIdent.ID() {
		return "", errors.New("message policy gate: sender agent ID does not match authenticated actor")
	}
	return sender.ProjectID, nil
}

// evaluateOriginMessagePolicies evaluates all matching enforce and shadow
// message policies across the origin unit and all resolved copy units in one
// coherent pre-effect pass (Contract §§3–8).
//
// When admitted, it mints a derivedAdmission pre-effect via mintCopyAdmission
// if len(in.copyTargets) > 0. When rejected, it persists enforce decision rows,
// enqueues shadow jobs, mints no admission, and returns a non-nil rejection.
func (s *Server) evaluateOriginMessagePolicies(ctx context.Context, in originPolicyEvalInput) (h2PolicyOutcome, *originPolicyRejection) {
	if !s.experimentEnabled(experiments.MessagePolicies) {
		return h2PolicyOutcome{}, nil
	}
	if s.messagePolicyStartupFailed() {
		return h2PolicyOutcome{}, &originPolicyRejection{
			httpStatus: http.StatusServiceUnavailable,
			code:       messagePolicyGateUnavailableCode,
			message:    "message policy gate unavailable: startup cleanup pending retry",
		}
	}
	if ctx.Err() != nil {
		return h2PolicyOutcome{}, &originPolicyRejection{
			httpStatus: 499,
			code:       "request_canceled",
			message:    "request context done",
		}
	}

	if in.originSnap.uncoveredPath != "" {
		s.recordMessagePolicyUncovered(in.originSnap)
		return h2PolicyOutcome{}, nil
	}
	if in.originSnap.surface == "" && len(in.copyTargets) == 0 {
		return h2PolicyOutcome{}, nil
	}

	var evalProjectID string
	if in.requireActorCrossCheck || in.senderIdent != nil {
		var authErr error
		evalProjectID, authErr = verifySenderAuthorityCrossCheck(in.sender, in.senderIdent)
		if authErr != nil {
			s.messageLog.Error("message policy gate: sender authority cross-check failed (fail-closed)",
				"error", authErr,
			)
			return h2PolicyOutcome{}, &originPolicyRejection{
				httpStatus: http.StatusForbidden,
				code:       ErrCodeMessageDenied,
				message:    "Message delivery denied",
			}
		}
	} else {
		if in.sender == nil || in.sender.ProjectID == "" {
			return h2PolicyOutcome{}, nil
		}
		evalProjectID = in.sender.ProjectID
	}
	in.originSnap.projectID = evalProjectID

	// Self-delivery exemption (CLI-SH §3.7, ptone/scion#9950): computed ONCE at
	// unit construction via messaging.IsSelfDelivery from server-derived
	// identity only, strictly AFTER verifySenderAuthorityCrossCheck above (load-
	// bearing order: sender/identity mismatches fail closed before reaching here).
	// Requires convKind == "direct" so an agent posting to its own endpoint with
	// a group conversation_id or group-resolving thread_id is never exempted.
	// Copy units (surface mention_delivery) are never self and stay gated,
	// including whole-send rejection when a copy is disallowed.
	originSelfDelivery := false
	if in.originSnap.surface == messagepolicy.SurfaceAgentDM &&
		in.originSnap.recipientKind == "agent" &&
		in.originSnap.convKind == "direct" {
		originSelfDelivery = isOriginSelfDelivery(in.senderIdent, in.originSnap.recipientID)
	}
	if originSelfDelivery {
		// Count self units skipped at policy evaluation (before any copy-unit
		// rejection).
		s.recordMessagePolicySelfExemption(in.originSnap.surface, evalProjectID, in.sender.ID)
		if len(in.copyTargets) == 0 {
			return h2PolicyOutcome{}, nil
		}
	}

	enabledTrue := true
	polList, err := s.store.ListMessagePolicies(ctx, store.MessagePolicyFilter{
		ProjectID: evalProjectID,
		Enabled:   &enabledTrue,
	}, store.ListOptions{
		Limit:          store.MaxMessagePoliciesPerProject,
		SkipTotalCount: true,
	})
	if err != nil {
		s.messageLog.Error("message policy gate: failed to load project policies (fail-closed)",
			"project_id", evalProjectID,
			"agent_id", in.sender.ID,
			"error", err,
		)
		return h2PolicyOutcome{}, &originPolicyRejection{storeErr: err}
	}
	if ctx.Err() != nil {
		return h2PolicyOutcome{}, &originPolicyRejection{
			httpStatus: 499,
			code:       "request_canceled",
			message:    "request context done",
		}
	}

	// Build unit list: unit 0 is origin, units 1..K are authorized copy targets.
	units := make([]policyEvalUnit, 0, 1+len(in.copyTargets))
	units = append(units, policyEvalUnit{
		isOrigin:     true,
		SelfDelivery: originSelfDelivery,
		snap:         in.originSnap,
	})
	for _, ct := range in.copyTargets {
		if ct.Agent == nil {
			continue
		}
		units = append(units, policyEvalUnit{
			isOrigin:     false,
			SelfDelivery: false,
			snap: h2FactSnapshot{
				surface:         messagepolicy.SurfaceMentionDelivery,
				projectID:       evalProjectID,
				senderID:        in.sender.ID,
				senderSlug:      in.sender.Slug,
				recipientKind:   "agent",
				recipientID:     ct.Agent.ID,
				recipientSlug:   ct.Agent.Slug,
				msgType:         "mention",
				introBody:       in.copyBody,
				msgBody:         in.copyBody,
				urgent:          in.copyUrgent,
				attachmentCount: in.copyAttachmentCount,
			},
		})
	}

	// Match policies across all units and apply per-send caps ONCE per policy
	// (Contract §7: enforce <= 10 active + <= 40 cap rows; shadow <= 10 active,
	// excess counted only).
	var (
		enforceMatches    []matchedPolicyUnits
		shadowMatches     []matchedPolicyUnits
		droppedShadow     int
		policySnapshotIDs []string
		policySnapshot    []copyPolicySnapshot
	)
	for i := range polList.Items {
		p := &polList.Items[i]
		// Mixed-version safety (R-C §1.5a / Low-2): count and log content-free
		// any chain IS NULL row written by an older replica after startup
		// cleanup, and do NOT skip it; let it flow through matching into
		// evaluateChainPolicyOnUnit, which resolves pre-run as
		// failed/chain_unsupported via the row's stored on_failed_reasons /
		// on_failed. The next startup deletes the row.
		if !p.HasChain() {
			s.recordMessagePolicyLegacyRowUnsupported(p)
		}
		var matchedIdxs []int
		for ui := range units {
			u := &units[ui]
			if u.SelfDelivery || u.snap.surface == "" {
				continue
			}
			recipAgentID := ""
			if u.snap.recipientKind == "agent" {
				recipAgentID = u.snap.recipientID
			}
			if p.Matches(u.snap.surface, u.snap.senderID, u.snap.recipientKind, recipAgentID) {
				matchedIdxs = append(matchedIdxs, ui)
			}
		}
		if len(matchedIdxs) == 0 {
			continue
		}
		policySnapshotIDs = append(policySnapshotIDs, p.ID)
		policySnapshot = append(policySnapshot, copyPolicySnapshot{
			PolicyID:    p.ID,
			Revision:    p.Revision,
			Mode:        p.Mode,
			ChainDigest: computePolicyChainDigest(p),
		})
		if p.Mode == store.MessagePolicyModeEnforce {
			enforceMatches = append(enforceMatches, matchedPolicyUnits{
				policy:   *p,
				unitIdxs: matchedIdxs,
			})
		} else if len(shadowMatches) < store.MaxActiveMatchingMessagePolicies {
			shadowMatches = append(shadowMatches, matchedPolicyUnits{
				policy:   *p,
				unitIdxs: matchedIdxs,
			})
		} else {
			droppedShadow++
		}
	}

	// Build Seam A copy snapshots pre-effect (lookup-only, zero conversation
	// creation) whenever there are authorized copy targets so both evaluation
	// and copy admission pinning use the exact same snapshot.
	humanMembers := in.preloadedHumans
	humanMembersLoaded := in.humansLoaded
	// Compute copy-snapshot unmentioned_agent_slugs needs strictly from active
	// ENFORCE policies (R2): shadow-only unmentioned lookups must never drive
	// enforce I/O or copy admission pinning/refusals.
	needUnmentionedCopies := false
	for i := 0; i < len(enforceMatches) && i < store.MaxActiveMatchingMessagePolicies; i++ {
		if slices.ContainsFunc(enforceMatches[i].unitIdxs, func(idx int) bool { return idx > 0 }) &&
			policyUsesUnmentionedAgentSlugs(&enforceMatches[i].policy) {
			needUnmentionedCopies = true
			break
		}
	}
	var copySnapshots []copyTargetSnapshot
	if len(in.copyTargets) > 0 {
		copySnapshots = make([]copyTargetSnapshot, 0, len(in.copyTargets))
		unitIdx := 1
		for _, ct := range in.copyTargets {
			if ct.Agent == nil {
				continue
			}
			ts, humans, loaded := s.buildCopyTargetSnapshot(
				ctx,
				in.sender,
				ct,
				in.copyBody,
				in.copyAttachmentCount,
				in.copyUrgent,
				humanMembers,
				humanMembersLoaded,
				needUnmentionedCopies,
			)
			humanMembers = humans
			humanMembersLoaded = loaded
			copySnapshots = append(copySnapshots, ts)
			units[unitIdx].snap = ts.snap
			units[unitIdx].facts = ts.facts
			units[unitIdx].factsUnavailable = ts.factsErr != nil
			units[unitIdx].unmentionedUnavailable = ts.unmentionedErr != nil
			units[unitIdx].hasUnmentioned = needUnmentionedCopies
			if ts.factsErr == nil {
				units[unitIdx].act = messagepolicy.NewChainBaseActivation(ts.facts)
				units[unitIdx].hasFacts = true
			}
			unitIdx++
		}
	}

	mintAdmission := func() *derivedAdmission {
		if len(copySnapshots) == 0 {
			return nil
		}
		sendID := in.sendID
		if sendID == "" {
			sendID = api.NewUUID()
		}
		return mintCopyAdmission(copyAdmissionMintInput{
			sendID:             sendID,
			senderAgentID:      in.sender.ID,
			senderIdentityKind: identityKindOf(in.senderIdent),
			evalProjectID:      evalProjectID,
			copyBody:           in.copyBody,
			snapshots:          copySnapshots,
			policySnapshotIDs:  policySnapshotIDs,
			policySnapshot:     policySnapshot,
		})
	}

	// Fast path: no enforce policies matched.
	if len(enforceMatches) == 0 {
		var shadowJob *messagePolicyShadowJob
		if len(shadowMatches) > 0 {
			shadowJob = buildMultiUnitShadowJob(shadowMatches, units, droppedShadow, evalProjectID)
		}
		return h2PolicyOutcome{
			humanMembers:       humanMembers,
			humanMembersLoaded: humanMembersLoaded,
			shadowJob:          shadowJob,
			copyAdmission:      mintAdmission(),
		}, nil
	}

	activeCount := len(enforceMatches)
	if activeCount > store.MaxActiveMatchingMessagePolicies {
		activeCount = store.MaxActiveMatchingMessagePolicies
	}
	activeEnforce := enforceMatches[:activeCount]
	capExceededEnforce := enforceMatches[activeCount:]

	// Build origin facts if any active enforce policy matches unit 0.
	originMatched := false
	originHasS1 := false
	needUnmentionedOrigin := false
	for i := range activeEnforce {
		if slices.Contains(activeEnforce[i].unitIdxs, 0) {
			originMatched = true
			if policyHasJudgmentStep(&activeEnforce[i].policy) {
				originHasS1 = true
			}
			if policyUsesUnmentionedAgentSlugs(&activeEnforce[i].policy) {
				needUnmentionedOrigin = true
			}
		}
	}
	originBodyTruncated := len(units[0].snap.msgBody) > messagepolicy.MaxBodyBytes
	if originMatched && (!originBodyTruncated || originHasS1) {
		builtFacts, humans, loaded, factsErr, unmentionedErr := s.buildH2MessagePolicyFacts(
			ctx, units[0].snap, humanMembers, humanMembersLoaded, needUnmentionedOrigin,
		)
		humanMembers = humans
		humanMembersLoaded = loaded
		units[0].factsUnavailable = factsErr != nil
		units[0].unmentionedUnavailable = unmentionedErr != nil
		units[0].hasUnmentioned = needUnmentionedOrigin
		if factsErr == nil {
			units[0].facts = builtFacts
			units[0].act = messagepolicy.NewChainBaseActivation(builtFacts)
			units[0].hasFacts = true
		}
	}

	budget := s.messagePolicyGate.makeSendBudget()
	soBudget := s.messagePolicyGate.systemOneSendBudget()

	rows := s.evaluateMatchedPoliciesAcrossUnits(ctx, activeEnforce, units, evalProjectID, budget, soBudget, store.MessagePolicyModeEnforce)

	// Append ONE policy_cap_exceeded row per excess enforce policy (Contract §7).
	for i := range capExceededEnforce {
		pol := &capExceededEnforce[i].policy
		firstUnitIdx := capExceededEnforce[i].unitIdxs[0]
		cls := messagepolicy.Classification{
			Class:  messagepolicy.ClassFailed,
			Reason: messagepolicy.ReasonPolicyCapExceeded,
		}
		s.recordMessagePolicyEvalMetric(cls.Class, store.MessagePolicyModeEnforce, units[firstUnitIdx].snap.surface, 0)
		outcome := messagepolicy.ResolveOutcome(cls.Class, cls.Reason, pol.OnUncertain, pol.OnFailed, pol.OnFailedReasons)
		rows = append(rows, unitPolicyEvalRow{
			policy:         pol,
			unitIdx:        firstUnitIdx,
			snap:           units[firstUnitIdx].snap,
			classification: cls,
			outcome:        outcome,
		})
	}

	if ctx.Err() != nil {
		return h2PolicyOutcome{}, &originPolicyRejection{
			httpStatus: 499,
			code:       "request_canceled",
			message:    "request context done",
		}
	}

	var firstReject *unitPolicyEvalRow
	for i := range rows {
		if rows[i].outcome == messagepolicy.OutcomeReject {
			firstReject = &rows[i]
			break
		}
	}

	if firstReject != nil {
		for i := range rows {
			r := &rows[i]
			tplData := messagepolicy.TemplateData{
				Policy:         r.policy.Name,
				Recipient:      r.snap.recipientSlug,
				JudgmentFlags:  r.classification.Judgments.Flags,
				JudgmentLabels: r.classification.Judgments.Labels,
			}
			action := store.MessagePolicyActionAdmitted
			if r.outcome == messagepolicy.OutcomeReject {
				action = store.MessagePolicyActionRejected
			}
			dec := buildMessagePolicyDecisionRecord(
				r.policy,
				r.snap,
				"",
				r.classification,
				action,
				r.outcome,
				tplData,
				r.elapsed,
			)
			s.persistMessagePolicyDecision(ctx, dec)
		}
		if len(shadowMatches) > 0 {
			s.recordMessagePolicyShadowCapDrop(evalProjectID, droppedShadow)
			job := buildMultiUnitShadowJob(shadowMatches, units, 0, evalProjectID)
			s.enqueueMessagePolicyShadow(*job)
		}

		pol := firstReject.policy
		tplData := messagepolicy.TemplateData{
			Policy:         pol.Name,
			Recipient:      firstReject.snap.recipientSlug,
			JudgmentFlags:  firstReject.classification.Judgments.Flags,
			JudgmentLabels: firstReject.classification.Judgments.Labels,
		}
		reason := renderClassificationRejectReason(pol, firstReject.classification, tplData)
		remediation := renderClassificationRejectRemediation(pol, firstReject.classification, tplData)

		s.messageLog.Info("outbound message rejected by message policy",
			"code", string(MessageDenialPolicyRejected),
			"policy", pol.Name,
			"policy_revision", pol.Revision,
			"class", firstReject.classification.Class,
			"surface", firstReject.snap.surface,
			"project_id", evalProjectID,
			"sender_id", firstReject.snap.senderID,
			"recipient_kind", firstReject.snap.recipientKind,
			"recipient_id", firstReject.snap.recipientID,
		)

		details := map[string]interface{}{
			"policy":          pol.Name,
			"policy_revision": pol.Revision,
			"class":           firstReject.classification.Class,
		}
		if remediation != "" {
			details["remediation"] = remediation
		}
		if prov := firstReject.classification.ChainProvenance; prov != nil &&
			prov.Source == messagepolicy.ChainSourceAuthored &&
			prov.Deciding != nil &&
			prov.Deciding.ID != "" {
			details["step"] = prov.Deciding.ID
			if prov.Deciding.Role != "" {
				details["role"] = prov.Deciding.Role
			}
		}
		return h2PolicyOutcome{}, &originPolicyRejection{
			httpStatus: http.StatusUnprocessableEntity,
			code:       string(MessageDenialPolicyRejected),
			message:    reason,
			details:    details,
		}
	}

	admittedDecisions := make([]*store.MessagePolicyDecision, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		tplData := messagepolicy.TemplateData{
			Policy:         r.policy.Name,
			Recipient:      r.snap.recipientSlug,
			JudgmentFlags:  r.classification.Judgments.Flags,
			JudgmentLabels: r.classification.Judgments.Labels,
		}
		admittedDecisions = append(admittedDecisions, buildMessagePolicyDecisionRecord(
			r.policy,
			r.snap,
			"",
			r.classification,
			store.MessagePolicyActionAdmitted,
			r.outcome,
			tplData,
			r.elapsed,
		))
	}

	var shadowJob *messagePolicyShadowJob
	if len(shadowMatches) > 0 {
		shadowJob = buildMultiUnitShadowJob(shadowMatches, units, droppedShadow, evalProjectID)
	}

	return h2PolicyOutcome{
		humanMembers:       humanMembers,
		humanMembersLoaded: humanMembersLoaded,
		admittedDecisions:  admittedDecisions,
		shadowJob:          shadowJob,
		copyAdmission:      mintAdmission(),
	}, nil
}

// evaluateMatchedPoliciesAcrossUnits evaluates active policies (enforce or
// shadow) across origin and copy units:
//   - Origin (unit 0) never shares with copies (different surface).
//   - Recipient-independent policies on copy units (surface mention_delivery)
//     are evaluated ONCE per send and fanned out to every valid matched copy
//     recipient (lowest RecipientID is primary with Usage; secondaries carry
//     CacheHit=true, unique EvalID, SourceEvalID, cleared Usage).
//   - Recipient-dependent policies on copy units are evaluated once per
//     matched copy unit (no cross-recipient sharing).
func (s *Server) evaluateMatchedPoliciesAcrossUnits(
	ctx context.Context,
	matches []matchedPolicyUnits,
	units []policyEvalUnit,
	projectID string,
	budget *ruleengine.BudgetTracker,
	soBudget time.Duration,
	mode string,
) []unitPolicyEvalRow {
	if len(matches) == 0 {
		return nil
	}

	ev := s.messagePolicyGate.evaluator

	// Determine recipient-independence per matched policy (only needed when it
	// matches copy units). Every active policy is chain-native (SP2 §2.2).
	isIndependent := make([]bool, len(matches))
	for i := range matches {
		hasCopy := slices.ContainsFunc(matches[i].unitIdxs, func(idx int) bool { return idx > 0 })
		if !hasCopy || ev == nil {
			continue
		}
		pol := &matches[i].policy
		if pol.HasChain() && pol.Chain != nil && pol.Chain.Version == store.MessagePolicyChainVersion {
			indep, err := ev.IsChainRecipientIndependentCached(ctx, pol.ID, pol.Revision, chainStepInputsFromStore(pol.Chain.Steps))
			if err == nil && indep {
				isIndependent[i] = true
			}
		}
	}

	// Compute the uniform per-mode weighted System One execution cap
	// (Σ J·U ≤ 110) once before any evaluation (R-C §1.2).
	chainCapped, _ := computeChainExecutionCap(matches, isIndependent)

	// Collect per-context System One evaluations under one shared soCtx for
	// this mode (enforce or shadow, never shared across modes).
	soCtx, soCancel := context.WithTimeout(ctx, soBudget)
	defer soCancel()

	// Phase A (P4+P5 §1.3): run admitted chain policies with >=1 judgment step
	// across origin, independent-copy, and dependent-copy partitions.
	phaseAChain := s.runPhaseAChainPartitions(soCtx, matches, units, isIndependent, chainCapped, projectID, budget, soBudget, mode)

	// Phase B: assemble decision rows in deterministic matches order.
	rows := make([]unitPolicyEvalRow, 0, len(matches)*2)
	for i := range matches {
		pol := &matches[i].policy

		// Capped chain policy (§1.4): emit ONE row on its first matched unit
		// with failed/system_one_cap_exceeded and zero provider I/O.
		if chainCapped[i] {
			firstUnitIdx := matches[i].unitIdxs[0]
			prov := messagepolicy.NewPreRunChainProvenance("", messagepolicy.ReasonSystemOneCapExceeded)
			prov.Digest = computePolicyChainDigest(pol)
			cls := messagepolicy.Classification{
				Class:           messagepolicy.ClassFailed,
				Reason:          messagepolicy.ReasonSystemOneCapExceeded,
				ChainProvenance: prov,
			}
			rows = append(rows, s.finalizeEvalRow(pol, firstUnitIdx, units[firstUnitIdx].snap, cls, 0, mode))
			continue
		}

		// 3a. Origin unit row (if matched).
		if slices.Contains(matches[i].unitIdxs, 0) {
			u := &units[0]
			var cls messagepolicy.Classification
			var elapsed time.Duration
			if phaseAChain.originRes[i].policy != nil {
				cls = phaseAChain.originRes[i].classification
				elapsed = phaseAChain.originRes[i].elapsed
			} else {
				cls, elapsed = s.evaluateChainPolicyOnUnit(ctx, pol, mode, 0, u.snap, u, budget)
			}
			rows = append(rows, s.finalizeEvalRow(pol, 0, u.snap, cls, elapsed, mode))
		}

		// 3b. Copy unit rows (if matched).
		var matchedCopies []int
		for _, ui := range matches[i].unitIdxs {
			if ui > 0 {
				matchedCopies = append(matchedCopies, ui)
			}
		}
		if len(matchedCopies) == 0 {
			continue
		}

		if isIndependent[i] {
			// Partition into unavailable-facts copy units vs valid copy units.
			var validCopies []int
			var unavailCopies []int
			for _, ui := range matchedCopies {
				u := &units[ui]
				if u.factsUnavailable || (u.unmentionedUnavailable && policyUsesUnmentionedAgentSlugs(pol)) {
					unavailCopies = append(unavailCopies, ui)
				} else {
					validCopies = append(validCopies, ui)
				}
			}

			for _, ui := range unavailCopies {
				prov := messagepolicy.NewPreRunChainProvenance("", messagepolicy.ReasonFactsUnavailable)
				prov.Digest = computePolicyChainDigest(pol)
				cls := messagepolicy.Classification{
					Class:           messagepolicy.ClassFailed,
					Reason:          messagepolicy.ReasonFactsUnavailable,
					ChainProvenance: prov,
				}
				rows = append(rows, s.finalizeEvalRow(pol, ui, units[ui].snap, cls, 0, mode))
			}

			if len(validCopies) > 0 {
				// Deterministic primary selection: lowest RecipientID (Contract §4 R4).
				sort.Slice(validCopies, func(a, b int) bool {
					return units[validCopies[a]].snap.recipientID < units[validCopies[b]].snap.recipientID
				})
				primaryUnitIdx := validCopies[0]
				primaryUnit := &units[primaryUnitIdx]

				var primaryCls messagepolicy.Classification
				var elapsed time.Duration
				if phaseAChain.indepCopyRes[i].policy != nil {
					primaryCls = phaseAChain.indepCopyRes[i].classification
					elapsed = phaseAChain.indepCopyRes[i].elapsed
				} else {
					primaryCls, elapsed = s.evaluateChainPolicyOnUnit(ctx, pol, mode, primaryUnitIdx, primaryUnit.snap, primaryUnit, budget)
				}

				// Primary row carries usage; secondary rows carry CacheHit=true,
				// unique member EvalID, cleared Usage, and SourceEvalID.
				rows = append(rows, s.finalizeEvalRow(pol, primaryUnitIdx, primaryUnit.snap, primaryCls, elapsed, mode))
				sourceEvalID := primaryCls.SourceEvalID
				primaryEvalID := ""
				if primaryCls.Evaluation != nil {
					primaryEvalID = primaryCls.Evaluation.EvalID
					if sourceEvalID == "" {
						sourceEvalID = primaryEvalID
					}
				}
				for _, secIdx := range validCopies[1:] {
					secCls := primaryCls
					var secEvalID string
					if primaryCls.Evaluation != nil {
						secCls.Evaluation = messagepolicy.CloneEvaluationForSecondary(primaryCls.Evaluation, pol.ID, pol.Revision)
						secCls.SourceEvalID = sourceEvalID
						secEvalID = secCls.Evaluation.EvalID
					}
					if primaryCls.ChainProvenance != nil {
						secCls.ChainProvenance = cloneChainProvenanceForSecondary(primaryCls.ChainProvenance, primaryEvalID, secEvalID)
					}
					rows = append(rows, s.finalizeEvalRow(pol, secIdx, units[secIdx].snap, secCls, elapsed, mode))
				}
			}
			continue
		}

		// Dependent policy: evaluate once per matched copy unit (U1).
		for _, ui := range matchedCopies {
			u := &units[ui]
			var cls messagepolicy.Classification
			var elapsed time.Duration
			if phaseAChain.depCopyRes[unitMatchKey{matchIdx: i, unitIdx: ui}].policy != nil {
				r := phaseAChain.depCopyRes[unitMatchKey{matchIdx: i, unitIdx: ui}]
				cls = r.classification
				elapsed = r.elapsed
			} else {
				cls, elapsed = s.evaluateChainPolicyOnUnit(ctx, pol, mode, ui, u.snap, u, budget)
			}
			rows = append(rows, s.finalizeEvalRow(pol, ui, u.snap, cls, elapsed, mode))
		}
	}

	return rows
}

func policyHasJudgmentStep(pol *store.MessagePolicy) bool {
	if pol == nil || !pol.HasChain() || pol.Chain == nil {
		return false
	}
	for _, st := range pol.Chain.Steps {
		if st.Role == store.MessagePolicyStepRoleJudgment {
			return true
		}
	}
	return false
}

func chainStepInputsFromStore(in []store.MessagePolicyStep) []messagepolicy.ChainStepInput {
	out := make([]messagepolicy.ChainStepInput, len(in))
	for i, st := range in {
		out[i] = messagepolicy.ChainStepInput{
			ID:             st.ID,
			Role:           st.Role,
			Dialect:        st.Dialect,
			Expr:           st.Expr,
			SystemOne:      st.SystemOne,
			Reason:         st.Reason,
			Remediation:    st.Remediation,
			VerdictMapping: verdictMappingInputFromStore(st.VerdictMapping),
		}
	}
	return out
}

// evaluateChainPolicyOnUnit evaluates a persisted chain policy on one unit.
// Unsupported chain shapes return failed/chain_unsupported via on_failed*.
// It never executes legacy columns.
func (s *Server) evaluateChainPolicyOnUnit(
	ctx context.Context,
	pol *store.MessagePolicy,
	mode string,
	_ int,
	snap h2FactSnapshot,
	u *policyEvalUnit,
	budget *ruleengine.BudgetTracker,
) (messagepolicy.Classification, time.Duration) {
	digest := computePolicyChainDigest(pol)
	preRunProv := func(reason string) *messagepolicy.ChainDecisionProvenance {
		p := messagepolicy.NewPreRunChainProvenance("", reason)
		p.Digest = digest
		return p
	}

	if pol == nil || pol.Chain == nil ||
		pol.Chain.Version != store.MessagePolicyChainVersion ||
		(mode != store.MessagePolicyModeEnforce && mode != store.MessagePolicyModeShadow) {
		return messagepolicy.Classification{
			Class:           messagepolicy.ClassFailed,
			Reason:          messagepolicy.ReasonChainUnsupported,
			ChainProvenance: preRunProv(messagepolicy.ReasonChainUnsupported),
		}, 0
	}
	steps := chainStepInputsFromStore(pol.Chain.Steps)
	if !messagepolicy.IsChainSupported(steps) {
		return messagepolicy.Classification{
			Class:           messagepolicy.ClassFailed,
			Reason:          messagepolicy.ReasonChainUnsupported,
			ChainProvenance: preRunProv(messagepolicy.ReasonChainUnsupported),
		}, 0
	}

	// Only CEL-only chains short-circuit whole-chain to body_truncated when
	// len(msgBody) > MaxBodyBytes. Chains with >=1 judgment step run through
	// Phase A (RunChainPartition), where System One handles per-field on_oversize
	// and any reached CEL step referencing message.body fails body_truncated.
	if len(snap.msgBody) > messagepolicy.MaxBodyBytes && !messagepolicy.ChainHasJudgmentSteps(steps) {
		return messagepolicy.Classification{
			Class:           messagepolicy.ClassFailed,
			Reason:          messagepolicy.ReasonBodyTruncated,
			ChainProvenance: preRunProv(messagepolicy.ReasonBodyTruncated),
		}, 0
	}
	if u == nil || u.factsUnavailable || !u.hasFacts || (u.unmentionedUnavailable && policyUsesUnmentionedAgentSlugs(pol)) {
		return messagepolicy.Classification{
			Class:           messagepolicy.ClassFailed,
			Reason:          messagepolicy.ReasonFactsUnavailable,
			ChainProvenance: preRunProv(messagepolicy.ReasonFactsUnavailable),
		}, 0
	}

	if fn := s.messagePolicyGate.evalOverride; fn != nil {
		start := time.Now()
		if c, handled := fn(ctx, pol, u.act, budget); handled {
			return c, time.Since(start)
		}
	}

	ev := s.messagePolicyGate.evaluator
	if ev == nil {
		cls := messagepolicy.ClassifyError(&ruleengine.UnsupportedDialectError{
			Dialect:  ruleengine.DialectCEL,
			Consumer: messagepolicy.ConsumerName,
			Reason:   ruleengine.ReasonConsumerNotRegistered,
		})
		cls.ChainProvenance = preRunProv(cls.Reason)
		return cls, 0
	}

	start := time.Now()
	cls := ev.EvaluateChain(
		ctx,
		pol.ID,
		pol.Revision,
		steps,
		pol.Chain.RejectReason,
		pol.Chain.RejectRemediation,
		u.facts,
		messagepolicy.WithBudget(budget),
	)
	return cls, time.Since(start)
}

func (s *Server) finalizeEvalRow(
	pol *store.MessagePolicy,
	unitIdx int,
	snap h2FactSnapshot,
	cls messagepolicy.Classification,
	elapsed time.Duration,
	mode string,
) unitPolicyEvalRow {
	s.recordMessagePolicyEvalMetric(cls.Class, mode, snap.surface, elapsed)
	if cls.AdmissionError {
		s.recordMessagePolicyAdmissionError(snap.projectID, pol.ID, pol.Name, cls.Reason)
	}
	outcome := messagepolicy.ResolveOutcome(
		cls.Class,
		cls.Reason,
		pol.OnUncertain,
		pol.OnFailed,
		pol.OnFailedReasons,
	)
	return unitPolicyEvalRow{
		policy:         pol,
		unitIdx:        unitIdx,
		snap:           snap,
		classification: cls,
		outcome:        outcome,
		elapsed:        elapsed,
	}
}

func buildMultiUnitShadowJob(shadowMatches []matchedPolicyUnits, units []policyEvalUnit, droppedCount int, projectID string) *messagePolicyShadowJob {
	pols := make([]store.MessagePolicy, len(shadowMatches))
	for i := range shadowMatches {
		pols[i] = shadowMatches[i].policy
	}
	unitsCopy := make([]policyEvalUnit, len(units))
	copy(unitsCopy, units)
	matchesCopy := make([]matchedPolicyUnits, len(shadowMatches))
	for i := range shadowMatches {
		matchesCopy[i] = matchedPolicyUnits{
			policy:   shadowMatches[i].policy,
			unitIdxs: slices.Clone(shadowMatches[i].unitIdxs),
		}
	}
	// Restore A1/A2 shadowCanReuseFacts separation per unit (R2): if any
	// matched shadow policy for unit ui reads conversation.unmentioned_agent_slugs
	// and enforce did not compute unmentioned slugs for unit ui, clear hasFacts
	// on the shadow copy so the shadow worker rebuilds facts in its own context.
	for ui := range unitsCopy {
		shadowNeedsUnmentioned := false
		for i := range matchesCopy {
			if slices.Contains(matchesCopy[i].unitIdxs, ui) && policyUsesUnmentionedAgentSlugs(&matchesCopy[i].policy) {
				shadowNeedsUnmentioned = true
				break
			}
		}
		if shadowNeedsUnmentioned && !unitsCopy[ui].hasUnmentioned {
			unitsCopy[ui].hasFacts = false
			unitsCopy[ui].unmentionedUnavailable = false
		}
	}
	snap := h2FactSnapshot{projectID: projectID}
	if len(unitsCopy) > 0 {
		snap = unitsCopy[0].snap
	}
	return &messagePolicyShadowJob{
		policies:      pols,
		snapshot:      snap,
		droppedCount:  droppedCount,
		multiUnits:    unitsCopy,
		shadowMatches: matchesCopy,
		projectID:     projectID,
	}
}

func (s *Server) processMultiUnitShadowJob(ctx context.Context, job messagePolicyShadowJob) {
	if ctx.Err() != nil {
		return
	}
	units := job.multiUnits
	// Lazily build facts for any unit (origin or copy) whose shadow policies
	// need facts (or unmentioned_agent_slugs) that enforce did not build (R2).
	for ui := range units {
		if units[ui].hasFacts || units[ui].factsUnavailable {
			continue
		}
		unitMatched := false
		unitHasS1 := false
		needUnmentioned := false
		for i := range job.shadowMatches {
			if slices.Contains(job.shadowMatches[i].unitIdxs, ui) {
				unitMatched = true
				if policyHasJudgmentStep(&job.shadowMatches[i].policy) {
					unitHasS1 = true
				}
				if policyUsesUnmentionedAgentSlugs(&job.shadowMatches[i].policy) {
					needUnmentioned = true
				}
			}
		}
		unitBodyTruncated := len(units[ui].snap.msgBody) > messagepolicy.MaxBodyBytes
		if unitMatched && (!unitBodyTruncated || unitHasS1) {
			builtFacts, _, _, factsErr, unmentionedErr := s.buildH2MessagePolicyFacts(ctx, units[ui].snap, nil, false, needUnmentioned)
			if ctx.Err() != nil {
				return
			}
			units[ui].factsUnavailable = factsErr != nil
			units[ui].unmentionedUnavailable = unmentionedErr != nil
			units[ui].hasUnmentioned = needUnmentioned
			if factsErr == nil {
				units[ui].facts = builtFacts
				units[ui].act = messagepolicy.NewChainBaseActivation(builtFacts)
				units[ui].hasFacts = true
			}
		}
	}

	budget := s.messagePolicyGate.makeSendBudget()
	soBudget := s.messagePolicyGate.systemOneSendBudget()
	rows := s.evaluateMatchedPoliciesAcrossUnits(ctx, job.shadowMatches, units, job.projectID, budget, soBudget, store.MessagePolicyModeShadow)
	if ctx.Err() != nil {
		return
	}
	for i := range rows {
		if ctx.Err() != nil {
			return
		}
		r := &rows[i]
		tplData := messagepolicy.TemplateData{
			Policy:         r.policy.Name,
			Recipient:      r.snap.recipientSlug,
			JudgmentFlags:  r.classification.Judgments.Flags,
			JudgmentLabels: r.classification.Judgments.Labels,
		}
		dec := buildMessagePolicyDecisionRecord(
			r.policy,
			r.snap,
			job.messageID,
			r.classification,
			store.MessagePolicyActionShadow,
			r.outcome,
			tplData,
			r.elapsed,
		)
		s.persistMessagePolicyDecision(ctx, dec)
	}
}
