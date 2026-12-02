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

package messagepolicy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
)

// IsChainSupported reports whether steps can be evaluated by the ChainRun
// runtime adapter: 1..MaxChainSteps steps, every step either
// {guard|violation, cel} or {judgment, system_one} (P4+P5 §1.8, F6).
func IsChainSupported(steps []ChainStepInput) bool {
	if len(steps) == 0 || len(steps) > MaxChainSteps {
		return false
	}
	for _, st := range steps {
		switch st.Role {
		case StepRoleGuard, StepRoleViolation:
			if st.Dialect != StepDialectCEL {
				return false
			}
		case StepRoleJudgment:
			if st.Dialect != StepDialectSystemOne {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// ChainJudgmentStepCount returns the number of judgment steps in steps.
func ChainJudgmentStepCount(steps []ChainStepInput) int {
	n := 0
	for _, st := range steps {
		if st.Role == StepRoleJudgment {
			n++
		}
	}
	return n
}

// ChainHasJudgmentSteps reports whether steps contains at least one judgment step.
func ChainHasJudgmentSteps(steps []ChainStepInput) bool {
	return ChainJudgmentStepCount(steps) > 0
}

// ExtractChainSystemOneRefs returns the sorted, deduplicated instance and pool
// names referenced by all judgment steps in steps. Returns nil when no judgment
// step declares an explicit binding reference.
func ExtractChainSystemOneRefs(steps []ChainStepSpec) []string {
	var all []string
	for _, st := range steps {
		if st.Role != StepRoleJudgment || len(st.SystemOne) == 0 {
			continue
		}
		refs := ExtractSystemOneRefs(string(st.SystemOne))
		for _, r := range refs {
			if !slices.Contains(all, r) {
				all = append(all, r)
			}
		}
	}
	if len(all) == 0 {
		return nil
	}
	slices.Sort(all)
	return all
}

// CompileChainJudgment compiles a judgment step's System One rule JSON with
// KindJudgment for use in ruleengine.ChainRun (P4+P5 §2.1).
func (e *Evaluator) CompileChainJudgment(ctx context.Context, rawRule string) (ruleengine.Compiled, error) {
	if strings.TrimSpace(rawRule) == "" {
		return ruleengine.Compiled{}, errors.New("messagepolicy: judgment step system_one must not be empty")
	}
	return e.engine.Compile(ctx, systemone.DialectName, rawRule, ruleengine.KindJudgment, SystemOneEnvironmentRef())
}

// celProgramReferencesMessageBody reports whether prog's checked AST references
// message.body via message.body, message["body"], has(message.body),
// "body" in message, comprehensions/macros, or any non-literal dynamic key /
// whole-map use of message. Fail-safe: returns true if the checked AST is
// missing or cannot be inspected.
func celProgramReferencesMessageBody(prog celengine.Program) bool {
	keys, dynamic, err := prog.MapKeyAccesses("message")
	if err != nil || dynamic {
		return true
	}
	return slices.Contains(keys, "body")
}

type chainEnricher struct {
	steps              []ChainStepInput
	bodyTruncatedSteps map[int]bool
}

func (e chainEnricher) Additions(step int, j ruleengine.JudgmentView) (map[string]any, error) {
	// Judgment (system_one) steps read only Input.Payload, never CEL Activation
	// bindings. Returning nil avoids hashing prior-step chain.* maps into the
	// IO step's admitted-input hash, which would otherwise cause round-2 groups
	// with different prior judgments to fail with incompatible_group (Audit M1).
	if step >= 0 && step < len(e.steps) && e.steps[step].Role == StepRoleJudgment {
		return nil, nil
	}
	// Oversize body guard for mixed judgment chains (R-C / audit-rcrf):
	// when the message body exceeds MaxBodyBytes, any reached CEL step whose
	// checked AST references message.body fails closed as body_truncated before
	// CEL evaluation so a padded tail can never bypass a body-referencing CEL
	// rule by evaluating only the 16 KiB prefix. Unreached steps (e.g. skipped
	// by an earlier guard) never hit Additions.
	if e.bodyTruncatedSteps[step] {
		return nil, &ruleengine.FailedError{
			Reason: ReasonBodyTruncated,
			Cause:  errors.New("messagepolicy: message.body exceeds MaxBodyBytes"),
		}
	}
	return map[string]any{
		"chain": BuildChainEnricherMap(e.steps, j),
	}, nil
}

// stepPolicyStepRecord holds per-step consumer-side handling and verdict_mapping
// comparison results recorded during StepPolicy execution.
type stepPolicyStepRecord struct {
	handling   string
	u3Reason   string // non-empty for U3 uncertain outcomes (mapping_not_applicable, metric_unavailable, below_floor)
	comparison *ChainMappingComparison
	observed   *float64 // /test only; never persisted (U5)
}

type stepPolicyRecorder struct {
	mu      sync.Mutex
	records map[int]stepPolicyStepRecord
}

func newStepPolicyRecorder() *stepPolicyRecorder {
	return &stepPolicyRecorder{
		records: make(map[int]stepPolicyStepRecord),
	}
}

func (r *stepPolicyRecorder) set(stepIdx int, rec stepPolicyStepRecord) {
	r.mu.Lock()
	r.records[stepIdx] = rec
	r.mu.Unlock()
}

func (r *stepPolicyRecorder) get(stepIdx int) (stepPolicyStepRecord, bool) {
	r.mu.Lock()
	rec, ok := r.records[stepIdx]
	r.mu.Unlock()
	return rec, ok
}

// makeChainStepPolicyWithRecorder returns the consumer-local StepPolicy for
// message-policy chains covering guard, violation, and judgment steps (SP1 §1.4,
// P4+P5 §1.2, §2.2).
func makeChainStepPolicyWithRecorder(steps []ChainStepInput, rec *stepPolicyRecorder) ruleengine.StepPolicy {
	return func(out ruleengine.StepOutcome) ruleengine.Control {
		if out.Index < 0 || out.Index >= len(steps) {
			return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}
		}
		st := steps[out.Index]
		switch out.Class {
		case ruleengine.StepClassPass:
			switch st.Role {
			case StepRoleGuard:
				if rec != nil {
					rec.set(out.Index, stepPolicyStepRecord{handling: HandlingContinue})
				}
				return ruleengine.Control{Stop: false}
			case StepRoleViolation:
				if rec != nil {
					rec.set(out.Index, stepPolicyStepRecord{handling: HandlingRejectViolation})
				}
				return ruleengine.Control{Stop: true, Verdict: ChainVerdictReject}
			case StepRoleJudgment:
				if st.VerdictMapping == nil {
					if rec != nil {
						rec.set(out.Index, stepPolicyStepRecord{handling: HandlingContinue})
					}
					return ruleengine.Control{Stop: false}
				}
				var eval *systemone.Evaluation
				if out.Judgment != nil {
					eval, _ = out.Judgment.Detail.(*systemone.Evaluation)
				}
				ctrl, stepRec := evaluateVerdictMappingStep(st.VerdictMapping, eval)
				if rec != nil {
					rec.set(out.Index, stepRec)
				}
				return ctrl
			default:
				return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}
			}

		case ruleengine.StepClassFail:
			switch st.Role {
			case StepRoleGuard:
				if rec != nil {
					rec.set(out.Index, stepPolicyStepRecord{handling: HandlingSkipPolicy})
				}
				return ruleengine.Control{Stop: true, Verdict: ChainVerdictSkipPolicy}
			case StepRoleViolation:
				if rec != nil {
					rec.set(out.Index, stepPolicyStepRecord{handling: HandlingContinue})
				}
				return ruleengine.Control{Stop: false}
			default:
				return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}
			}

		default:
			// Engine class != pass/fail (uncertain, failed, budget, canceled):
			// terminal stop. Mapping is NEVER consulted (C3 rule 1).
			if rec != nil {
				cls := mapEngineStepError(out)
				handling := HandlingOutcomeFailed + cls.Reason
				if cls.Class == ClassUncertain {
					handling = HandlingOutcomeUncert + cls.Reason
				}
				rec.set(out.Index, stepPolicyStepRecord{handling: handling})
			}
			return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}
		}
	}
}

// evaluateVerdictMappingStep evaluates vm against a passing System One
// evaluation in strict C3 precedence (P4+P5 §1.2):
//  1. Engine class != pass handled before this function is called.
//  2. Question unanswered or refused/abstained (non-required) -> uncertain/mapping_not_applicable (U3).
//  3. Metric (or floor metric) absent from answers[q].metrics/native_metrics -> uncertain/metric_unavailable (U3).
//  4. Floor not met -> uncertain/below_floor (U3).
//  5. answer_match (if set) AND (metric op threshold) -> Stop with vm.Verdict.
//  6. Otherwise continue.
func evaluateVerdictMappingStep(vm *VerdictMappingInput, eval *systemone.Evaluation) (ruleengine.Control, stepPolicyStepRecord) {
	if vm == nil {
		return ruleengine.Control{Stop: false}, stepPolicyStepRecord{handling: HandlingContinue}
	}

	buildComparison := func(met bool) *ChainMappingComparison {
		comp := &ChainMappingComparison{
			Question:  vm.Question,
			Metric:    vm.Metric,
			Op:        vm.Op,
			Threshold: vm.Threshold,
			Met:       met,
		}
		if vm.Floor != nil {
			comp.Floor = &ChainMappingFloor{
				Metric: vm.Floor.Metric,
				Op:     vm.Floor.Op,
				Value:  vm.Floor.Value,
			}
		}
		return comp
	}

	// C3.2: question missing or not answered (unanswered, or non-required refused/abstained).
	if eval == nil || eval.Answers == nil {
		return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}, stepPolicyStepRecord{
			handling: HandlingOutcomeUncert + ReasonMappingNotApplicable,
			u3Reason: ReasonMappingNotApplicable,
		}
	}
	ans, ok := eval.Answers[vm.Question]
	if !ok || ans.Status != provider.AnswerStatusAnswered || ans.Abstained {
		return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}, stepPolicyStepRecord{
			handling: HandlingOutcomeUncert + ReasonMappingNotApplicable,
			u3Reason: ReasonMappingNotApplicable,
		}
	}

	// C3.3: metric lookup in answers[q].metrics / native_metrics.
	obsVal, hasMetric := lookupAnswerMetric(ans, vm.Metric)
	if !hasMetric {
		return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}, stepPolicyStepRecord{
			handling: HandlingOutcomeUncert + ReasonMetricUnavailable,
			u3Reason: ReasonMetricUnavailable,
		}
	}
	obsCopy := obsVal

	// C3.4: optional floor check.
	if vm.Floor != nil {
		floorVal, hasFloor := lookupAnswerMetric(ans, vm.Floor.Metric)
		if !hasFloor {
			return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}, stepPolicyStepRecord{
				handling: HandlingOutcomeUncert + ReasonMetricUnavailable,
				u3Reason: ReasonMetricUnavailable,
				observed: &obsCopy,
			}
		}
		if !compareMetricValue(floorVal, vm.Floor.Op, vm.Floor.Value) {
			return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}, stepPolicyStepRecord{
				handling:   HandlingOutcomeUncert + ReasonBelowFloor,
				u3Reason:   ReasonBelowFloor,
				comparison: buildComparison(false),
				observed:   &obsCopy,
			}
		}
	}

	// C3.5: answer_match (if set) AND metric op threshold.
	answerMatched := true
	if vm.AnswerMatch != nil {
		if vm.AnswerMatch.Bool != nil {
			answerMatched = ans.Bool != nil && *ans.Bool == *vm.AnswerMatch.Bool
		} else if vm.AnswerMatch.Choice != "" {
			answerMatched = ans.Choice != nil && *ans.Choice == vm.AnswerMatch.Choice
		} else {
			answerMatched = false
		}
	}
	thresholdMet := compareMetricValue(obsVal, vm.Op, vm.Threshold)
	met := answerMatched && thresholdMet
	comp := buildComparison(met)

	if met {
		if vm.Verdict == ChainVerdictReject {
			return ruleengine.Control{Stop: true, Verdict: ChainVerdictReject}, stepPolicyStepRecord{
				handling:   HandlingRejectMapping,
				comparison: comp,
				observed:   &obsCopy,
			}
		}
		return ruleengine.Control{Stop: true, Verdict: ChainVerdictSkipPolicy}, stepPolicyStepRecord{
			handling:   HandlingSkipPolicy,
			comparison: comp,
			observed:   &obsCopy,
		}
	}

	// C3.6: continue.
	return ruleengine.Control{Stop: false}, stepPolicyStepRecord{
		handling:   HandlingContinue,
		comparison: comp,
		observed:   &obsCopy,
	}
}

func lookupAnswerMetric(ans systemone.AnswerRecord, name string) (float64, bool) {
	if m, ok := ans.Metrics[name]; ok {
		return m.Value, true
	}
	if m, ok := ans.NativeMetrics[name]; ok {
		return m.Value, true
	}
	return 0, false
}

func compareMetricValue(observed float64, op string, target float64) bool {
	switch op {
	case ">=":
		return observed >= target
	case ">":
		return observed > target
	case "<=":
		return observed <= target
	case "<":
		return observed < target
	default:
		return false
	}
}

// stepGroupProvenance records consumer-side group and batch-cloning provenance
// for one step of a ChainRun.
type stepGroupProvenance struct {
	isSecondary     bool
	sourceEvalID    string
	sharedBatchEval bool
}

// classifyChainResultWithMeta maps a completed ChainResult (with StepPolicy
// recorder, optional group secondary provenance, policy ID/revision, and
// chain_digest) into a consumer Classification (P4+P5 §§1.2, 2.2, 2.3, 2.5).
func classifyChainResultWithMeta(
	res ruleengine.ChainResult,
	steps []ChainStepInput,
	rec *stepPolicyRecorder,
	groupProv map[int]stepGroupProvenance,
	policyID string,
	revision int64,
	source string,
	digest string,
	chainRejectReason string,
	chainRejectRemediation string,
) Classification {
	if source == "" {
		source = ChainSourceAuthored
	}

	// Extract per-step *systemone.Evaluation (applying secondary group cloning
	// for non-leader group members) and track the deciding/last judgment step.
	type stepEvalInfo struct {
		eval         *systemone.Evaluation
		sourceEvalID string
		cacheHit     bool
	}
	stepEvals := make(map[int]stepEvalInfo)
	lastJudgmentStepIdx := -1
	decidingIdx := -1
	if res.Stopped {
		decidingIdx = res.Deciding.Index
	}

	for _, s := range res.Steps {
		var eval *systemone.Evaluation
		if s.Judgment != nil {
			eval, _ = s.Judgment.Detail.(*systemone.Evaluation)
		}
		if eval == nil && s.Err != nil {
			eval, _ = systemone.EvaluationFrom(s.Err)
		}
		if eval == nil {
			continue
		}
		info := stepEvalInfo{eval: eval}
		gp := groupProv[s.Index]
		if gp.isSecondary {
			leaderEvalID := gp.sourceEvalID
			if leaderEvalID == "" {
				leaderEvalID = eval.EvalID
			}
			cloned := CloneEvaluationForSecondary(eval, policyID, revision)
			info.eval = cloned
			info.sourceEvalID = leaderEvalID
			info.cacheHit = true
		} else if gp.sharedBatchEval || (policyID != "" && eval.Rule.RuleID != policyID) {
			// Part I (B)(iii) / P2: deterministically clone any shared read-only
			// Evaluation for distinct non-secondary members (fresh EvalID, own
			// RuleID/Revision, Usage=nil, cache_hit=false, no source_eval_id),
			// never mutating the source.
			info.eval = CloneEvaluationForBatchMember(eval, policyID, revision)
		}
		stepEvals[s.Index] = info
		if s.Index >= 0 && s.Index < len(steps) && steps[s.Index].Role == StepRoleJudgment {
			lastJudgmentStepIdx = s.Index
		}
	}

	// Choose the primary evaluation for the `evaluation` column (§2.3):
	// the deciding judgment step if deciding is a judgment step, else the last
	// executed judgment step.
	primaryEvalStepIdx := -1
	if decidingIdx >= 0 {
		if _, ok := stepEvals[decidingIdx]; ok {
			primaryEvalStepIdx = decidingIdx
		}
	}
	if primaryEvalStepIdx < 0 {
		primaryEvalStepIdx = lastJudgmentStepIdx
	}

	var primaryEval *systemone.Evaluation
	var primarySourceEvalID string
	if primaryEvalStepIdx >= 0 {
		if info, ok := stepEvals[primaryEvalStepIdx]; ok {
			primaryEval = info.eval
			primarySourceEvalID = info.sourceEvalID
		}
	}

	var observedMetrics map[string]float64
	stepTraces := make([]ChainDecisionStepTrace, 0, len(res.Steps))
	for _, s := range res.Steps {
		var id, role string
		if s.Index >= 0 && s.Index < len(steps) {
			id = steps[s.Index].ID
			role = steps[s.Index].Role
		}
		durMs := s.Elapsed.Milliseconds()
		if durMs < 0 {
			durMs = 0
		}
		// Consumer-local provenance mapping (arch-policy-chain): when a CEL step
		// fails through the oversize-body enricher guard, the engine StepOutcome
		// carries ReasonInvalidEnrichment with Err wrapping FailedError{body_truncated}.
		// Persist "body_truncated" on ChainDecisionStepTrace.Reason without altering
		// any other invalid_enrichment error.
		reason := s.Reason
		if reason == ruleengine.ReasonInvalidEnrichment && s.Err != nil {
			var fe *ruleengine.FailedError
			if errors.As(s.Err, &fe) && fe.Reason == ReasonBodyTruncated {
				reason = ReasonBodyTruncated
			}
		}
		var batchSummary *ruleengine.BatchSummary
		if s.Provenance != nil {
			switch b := s.Provenance[ruleengine.ProvenanceKeyBatch].(type) {
			case ruleengine.BatchSummary:
				cp := b
				batchSummary = &cp
			case *ruleengine.BatchSummary:
				if b != nil {
					cp := *b
					batchSummary = &cp
				}
			}
		}
		tr := ChainDecisionStepTrace{
			Index:      s.Index,
			ID:         id,
			Role:       role,
			Dialect:    s.Dialect,
			Class:      string(s.Class),
			Reason:     reason,
			DurationMs: durMs,
			GroupID:    s.GroupID,
			Batch:      batchSummary,
		}
		if rec != nil {
			if sr, ok := rec.get(s.Index); ok {
				tr.Handling = sr.handling
				if sr.observed != nil && id != "" {
					if observedMetrics == nil {
						observedMetrics = make(map[string]float64)
					}
					observedMetrics[id] = *sr.observed
				}
			}
		}
		if info, ok := stepEvals[s.Index]; ok && info.eval != nil {
			tr.EvalID = info.eval.EvalID
			tr.SourceEvalID = info.sourceEvalID
			tr.CacheHit = info.cacheHit
			// §2.5: second judgment's C5-allowlisted projection only when it is
			// NOT the one placed in the `evaluation` column.
			if s.Index != primaryEvalStepIdx {
				tr.Evaluation = ProjectEvaluationWithSource(info.eval, info.sourceEvalID)
			}
		}
		stepTraces = append(stepTraces, tr)
	}

	prov := &ChainDecisionProvenance{
		Version:    ChainVersion,
		Source:     source,
		Digest:     digest,
		Through:    res.Through,
		Steps:      stepTraces,
		Unexecuted: res.Unexecuted,
	}

	extractedJudgments := ExtractJudgments(primaryEval)

	if res.Stopped {
		dec := res.Deciding
		var decStep ChainStepInput
		if dec.Index >= 0 && dec.Index < len(steps) {
			decStep = steps[dec.Index]
			prov.Deciding = &ChainDecidingStep{
				Index: dec.Index,
				ID:    decStep.ID,
				Role:  decStep.Role,
			}
		}
		prov.EngineClass = string(dec.Class)

		var decRec stepPolicyStepRecord
		hasDecRec := false
		if rec != nil {
			decRec, hasDecRec = rec.get(dec.Index)
		}
		if hasDecRec && decRec.comparison != nil {
			prov.Comparison = decRec.comparison
		}

		switch res.Verdict {
		case ChainVerdictReject:
			if hasDecRec && decRec.handling != "" {
				prov.ConsumerHandling = decRec.handling
			} else {
				prov.ConsumerHandling = HandlingRejectViolation
			}
			prov.Verdict = ChainVerdictReject
			reason := decStep.Reason
			if strings.TrimSpace(reason) == "" {
				reason = chainRejectReason
			}
			remediation := decStep.Remediation
			if strings.TrimSpace(remediation) == "" {
				remediation = chainRejectRemediation
			}
			return Classification{
				Class:               ClassViolation,
				Evaluation:          primaryEval,
				SourceEvalID:        primarySourceEvalID,
				Judgments:           extractedJudgments,
				ChainProvenance:     prov,
				DecidingReason:      reason,
				DecidingRemediation: remediation,
				ObservedMetrics:     observedMetrics,
			}

		case ChainVerdictSkipPolicy:
			prov.ConsumerHandling = HandlingSkipPolicy
			prov.Verdict = ChainVerdictSkipPolicy
			return Classification{
				Class:           ClassPass,
				Evaluation:      primaryEval,
				SourceEvalID:    primarySourceEvalID,
				Judgments:       extractedJudgments,
				ChainProvenance: prov,
				ObservedMetrics: observedMetrics,
			}

		default:
			// Check for U3 consumer-level uncertain outcome from verdict_mapping.
			if hasDecRec && decRec.u3Reason != "" {
				prov.ConsumerHandling = HandlingOutcomeUncert + decRec.u3Reason
				prov.Verdict = ChainVerdictError
				return Classification{
					Class:           ClassUncertain,
					Reason:          decRec.u3Reason,
					Evaluation:      primaryEval,
					SourceEvalID:    primarySourceEvalID,
					Judgments:       extractedJudgments,
					ChainProvenance: prov,
					ObservedMetrics: observedMetrics,
				}
			}

			cls := mapEngineStepError(dec)
			if cls.Class == ClassUncertain {
				prov.ConsumerHandling = HandlingOutcomeUncert + cls.Reason
			} else {
				prov.ConsumerHandling = HandlingOutcomeFailed + cls.Reason
			}
			prov.Verdict = ChainVerdictError
			cls.Evaluation = primaryEval
			cls.SourceEvalID = primarySourceEvalID
			cls.Judgments = extractedJudgments
			cls.ChainProvenance = prov
			cls.ObservedMetrics = observedMetrics
			return cls
		}
	}

	// Reached end of chain without stopping: allow (this policy only).
	if len(res.Steps) > 0 {
		prov.EngineClass = string(res.Steps[len(res.Steps)-1].Class)
	} else {
		prov.EngineClass = string(ruleengine.StepClassPass)
	}
	prov.ConsumerHandling = HandlingContinue
	prov.Verdict = ChainVerdictAllow
	return Classification{
		Class:           ClassPass,
		Evaluation:      primaryEval,
		SourceEvalID:    primarySourceEvalID,
		Judgments:       extractedJudgments,
		ChainProvenance: prov,
		ObservedMetrics: observedMetrics,
	}
}

// chainStepSpecsFromInputs converts ChainStepInput slice to ChainStepSpec slice
// for digest computation.
func chainStepSpecsFromInputs(in []ChainStepInput) []ChainStepSpec {
	out := make([]ChainStepSpec, len(in))
	for i, st := range in {
		out[i] = ChainStepSpec{
			ID:                st.ID,
			Role:              st.Role,
			Dialect:           st.Dialect,
			Expr:              st.Expr,
			SystemOne:         st.SystemOne,
			Reason:            st.Reason,
			Remediation:       st.Remediation,
			VerdictMapping:    st.VerdictMapping,
			HasVerdictMapping: st.VerdictMapping != nil,
		}
	}
	return out
}

// classifyChainCompileErr converts a pre-run System One compile error (including
// dialect_disabled when hub.system_one is off) into a Classification with
// pre-run provenance.
func (e *Evaluator) classifyChainCompileErr(err error, digest string) Classification {
	cls := e.classifySystemOneCompileError(err)
	engineClass := string(ruleengine.StepClassFailed)
	if cls.Reason == celengine.ReasonCanceled {
		engineClass = string(ruleengine.StepClassCanceled)
	}
	prov := NewPreRunChainProvenance(engineClass, cls.Reason)
	prov.Digest = digest
	cls.ChainProvenance = prov
	return cls
}
