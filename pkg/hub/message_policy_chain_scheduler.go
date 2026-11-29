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
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
)

// maxSystemOneExecutionsPerMode is the D1 per-mode System One execution ceiling
// shared across legacy System One policies (counted first, never capped) and
// chain-native policies with judgment steps (SP2 §2.4, P4+P5 §1.4).
const maxSystemOneExecutionsPerMode = 110

func verdictMappingInputFromStore(vm *store.MessagePolicyVerdictMapping) *messagepolicy.VerdictMappingInput {
	if vm == nil {
		return nil
	}
	out := &messagepolicy.VerdictMappingInput{
		Question:  vm.Question,
		Metric:    vm.Metric,
		Op:        vm.Op,
		Threshold: vm.Threshold,
		Verdict:   vm.Verdict,
	}
	if vm.AnswerMatch != nil {
		am := &messagepolicy.AnswerMatchInput{
			Choice: vm.AnswerMatch.Choice,
		}
		if vm.AnswerMatch.Bool != nil {
			b := *vm.AnswerMatch.Bool
			am.Bool = &b
		}
		out.AnswerMatch = am
	}
	if vm.Floor != nil {
		out.Floor = &messagepolicy.MetricFloorInput{
			Metric: vm.Floor.Metric,
			Op:     vm.Floor.Op,
			Value:  vm.Floor.Value,
		}
	}
	return out
}

func computePolicyChainDigest(pol *store.MessagePolicy) string {
	if pol == nil {
		return ""
	}
	if pol.HasChain() {
		if pol.Chain == nil {
			return ""
		}
		d, err := messagepolicy.ComputeChainDigest(
			chainStepSpecsFromStore(pol.Chain.Steps),
			pol.Chain.RejectReason,
			pol.Chain.RejectRemediation,
		)
		if err != nil {
			return ""
		}
		return d
	}
	d, err := messagepolicy.ComputeLegacyChainDigest(
		pol.ViolationRule,
		pol.SystemOneRule,
		pol.RejectReason,
		pol.RejectRemediation,
	)
	if err != nil {
		return ""
	}
	return d
}

// computeChainExecutionCap evaluates the P4+P5 §1.4 D1 weighted execution cap
// once per mode per send, after the existing 10-policy cap and matching, and
// before any evaluation:
//   - U(p) = [matches origin] + (independent(p) ? [matches >=1 copy] : #matched copies)
//   - L = sum over legacy System One policies of 1 * U(p) (never capped)
//   - W(p) = J(p) * U(p) for supported chain-native policies with J(p) > 0
//   - Walk matches in order with running total Wc:
//     J == 0 -> always admitted;
//     J > 0  -> if !cut && Wc + W(p) <= 110 - L -> admit & Wc += W(p), else cut
//     (p and every later chain-native policy with J > 0 are capped; no bin-packing).
func computeChainExecutionCap(
	matches []matchedPolicyUnits,
	isIndependent []bool,
	chainsEnabled bool,
) (capped []bool, legacyWeight int, chainWeight int) {
	capped = make([]bool, len(matches))
	if len(matches) == 0 {
		return capped, 0, 0
	}

	unitWeight := func(i int) int {
		uOrigin := 0
		copyCount := 0
		for _, ui := range matches[i].unitIdxs {
			if ui == 0 {
				uOrigin = 1
			} else if ui > 0 {
				copyCount++
			}
		}
		uCopy := 0
		if copyCount > 0 {
			if isIndependent[i] {
				uCopy = 1
			} else {
				uCopy = copyCount
			}
		}
		return uOrigin + uCopy
	}

	for i := range matches {
		pol := &matches[i].policy
		if !pol.HasChain() && strings.TrimSpace(pol.SystemOneRule) != "" {
			legacyWeight += unitWeight(i)
		}
	}

	if !chainsEnabled {
		// Flag-off stays failed/chain_disabled on every path (§1.8).
		return capped, legacyWeight, 0
	}

	budgetRemaining := maxSystemOneExecutionsPerMode - legacyWeight
	if budgetRemaining < 0 {
		budgetRemaining = 0
	}

	cut := false
	for i := range matches {
		pol := &matches[i].policy
		if !pol.HasChain() || pol.Chain == nil || pol.Chain.Version != store.MessagePolicyChainVersion {
			continue
		}
		steps := chainStepInputsFromStore(pol.Chain.Steps)
		if !messagepolicy.IsChainSupported(steps) {
			// Unsupported shapes stay failed/chain_unsupported (§1.8).
			continue
		}
		j := messagepolicy.ChainJudgmentStepCount(steps)
		if j == 0 {
			// CEL-only chains contribute 0 and are never capped.
			continue
		}
		w := j * unitWeight(i)
		if !cut && chainWeight+w <= budgetRemaining {
			chainWeight += w
		} else {
			cut = true
			capped[i] = true
		}
	}

	return capped, legacyWeight, chainWeight
}

type unitMatchKey struct {
	matchIdx int
	unitIdx  int
}

type phaseAChainResults struct {
	originRes    map[int]policyEvalResult
	indepCopyRes map[int]policyEvalResult
	depCopyRes   map[unitMatchKey]policyEvalResult
}

// runPhaseAChainPartitions executes admitted chain-native policies with >=1
// judgment step across all three partition classes in deterministic order:
// origin -> independent-copy (primary valid copy unit by lowest RecipientID)
// -> each dependent copy unit sequentially (P4+P5 §1.3).
func (s *Server) runPhaseAChainPartitions(
	soCtx context.Context,
	matches []matchedPolicyUnits,
	units []policyEvalUnit,
	isIndependent []bool,
	capped []bool,
	projectID string,
	budget *ruleengine.BudgetTracker,
	soBudget time.Duration,
	mode string,
) phaseAChainResults {
	out := phaseAChainResults{
		originRes:    make(map[int]policyEvalResult),
		indepCopyRes: make(map[int]policyEvalResult),
		depCopyRes:   make(map[unitMatchKey]policyEvalResult),
	}
	ev := s.messagePolicyGate.evaluator
	if ev == nil || !s.experimentEnabled(experiments.MessagePolicyChains) {
		return out
	}
	if mode != store.MessagePolicyModeEnforce && mode != store.MessagePolicyModeShadow {
		return out
	}

	evalCtx := soCtx
	if projectID != "" {
		evalCtx = systemoneruntime.WithEvalProjectID(soCtx, projectID)
	}

	isAdmittedJudgmentChain := func(i int) ([]messagepolicy.ChainStepInput, bool) {
		if capped[i] {
			return nil, false
		}
		pol := &matches[i].policy
		if !pol.HasChain() || pol.Chain == nil || pol.Chain.Version != store.MessagePolicyChainVersion {
			return nil, false
		}
		steps := chainStepInputsFromStore(pol.Chain.Steps)
		if !messagepolicy.IsChainSupported(steps) || !messagepolicy.ChainHasJudgmentSteps(steps) {
			return nil, false
		}
		return steps, true
	}

	// 1. Origin partition (unit 0).
	if len(units) > 0 && !units[0].factsUnavailable && units[0].hasFacts && len(units[0].snap.msgBody) <= messagepolicy.MaxBodyBytes {
		var originPols []messagepolicy.ChainPartitionPolicy
		for i := range matches {
			if !slices.Contains(matches[i].unitIdxs, 0) {
				continue
			}
			pol := &matches[i].policy
			if units[0].unmentionedUnavailable && policyUsesUnmentionedAgentSlugs(pol) {
				continue
			}
			steps, ok := isAdmittedJudgmentChain(i)
			if !ok {
				continue
			}
			originPols = append(originPols, messagepolicy.ChainPartitionPolicy{
				Index:             i,
				PolicyID:          pol.ID,
				PolicyName:        pol.Name,
				Revision:          pol.Revision,
				Steps:             steps,
				RejectReason:      pol.Chain.RejectReason,
				RejectRemediation: pol.Chain.RejectRemediation,
				Digest:            computePolicyChainDigest(pol),
			})
		}
		if len(originPols) > 0 {
			res := ev.RunChainPartition(evalCtx, originPols, projectID, units[0].facts, budget, soBudget)
			for _, r := range res {
				out.originRes[r.Index] = policyEvalResult{
					policy:         &matches[r.Index].policy,
					classification: r.Classification,
					elapsed:        r.Elapsed,
				}
			}
		}
	}

	// 2. Independent-copy partition (evaluated ONCE on the primary valid copy
	// unit selected by lowest RecipientID, matching Phase B).
	var indepPols []messagepolicy.ChainPartitionPolicy
	var indepPrimaryUnit *policyEvalUnit
	for i := range matches {
		if !isIndependent[i] {
			continue
		}
		pol := &matches[i].policy
		steps, ok := isAdmittedJudgmentChain(i)
		if !ok {
			continue
		}
		var validCopies []int
		for _, ui := range matches[i].unitIdxs {
			if ui <= 0 {
				continue
			}
			u := &units[ui]
			if u.factsUnavailable || !u.hasFacts || (u.unmentionedUnavailable && policyUsesUnmentionedAgentSlugs(pol)) {
				continue
			}
			if len(u.snap.msgBody) > messagepolicy.MaxBodyBytes {
				continue
			}
			validCopies = append(validCopies, ui)
		}
		if len(validCopies) == 0 {
			continue
		}
		sort.Slice(validCopies, func(a, b int) bool {
			return units[validCopies[a]].snap.recipientID < units[validCopies[b]].snap.recipientID
		})
		if indepPrimaryUnit == nil {
			indepPrimaryUnit = &units[validCopies[0]]
		}
		indepPols = append(indepPols, messagepolicy.ChainPartitionPolicy{
			Index:             i,
			PolicyID:          pol.ID,
			PolicyName:        pol.Name,
			Revision:          pol.Revision,
			Steps:             steps,
			RejectReason:      pol.Chain.RejectReason,
			RejectRemediation: pol.Chain.RejectRemediation,
			Digest:            computePolicyChainDigest(pol),
		})
	}
	if len(indepPols) > 0 && indepPrimaryUnit != nil {
		res := ev.RunChainPartition(evalCtx, indepPols, projectID, indepPrimaryUnit.facts, budget, soBudget)
		for _, r := range res {
			out.indepCopyRes[r.Index] = policyEvalResult{
				policy:         &matches[r.Index].policy,
				classification: r.Classification,
				elapsed:        r.Elapsed,
			}
		}
	}

	// 3. Dependent-copy partitions: one partition per copy unit sequentially.
	for ui := 1; ui < len(units); ui++ {
		u := &units[ui]
		if u.factsUnavailable || !u.hasFacts || len(u.snap.msgBody) > messagepolicy.MaxBodyBytes {
			continue
		}
		var depPols []messagepolicy.ChainPartitionPolicy
		for i := range matches {
			if isIndependent[i] || !slices.Contains(matches[i].unitIdxs, ui) {
				continue
			}
			pol := &matches[i].policy
			if u.unmentionedUnavailable && policyUsesUnmentionedAgentSlugs(pol) {
				continue
			}
			steps, ok := isAdmittedJudgmentChain(i)
			if !ok {
				continue
			}
			depPols = append(depPols, messagepolicy.ChainPartitionPolicy{
				Index:             i,
				PolicyID:          pol.ID,
				PolicyName:        pol.Name,
				Revision:          pol.Revision,
				Steps:             steps,
				RejectReason:      pol.Chain.RejectReason,
				RejectRemediation: pol.Chain.RejectRemediation,
				Digest:            computePolicyChainDigest(pol),
			})
		}
		if len(depPols) > 0 {
			res := ev.RunChainPartition(evalCtx, depPols, projectID, u.facts, budget, soBudget)
			for _, r := range res {
				out.depCopyRes[unitMatchKey{matchIdx: r.Index, unitIdx: ui}] = policyEvalResult{
					policy:         &matches[r.Index].policy,
					classification: r.Classification,
					elapsed:        r.Elapsed,
				}
			}
		}
	}

	return out
}

// cloneChainProvenanceForSecondary clones prov for a secondary copy unit in an
// independent-copy fan-out, updating EvalID/SourceEvalID/CacheHit on judgment
// steps to match the secondary evaluation.
func cloneChainProvenanceForSecondary(
	prov *messagepolicy.ChainDecisionProvenance,
	primaryEvalID string,
	secondaryEvalID string,
) *messagepolicy.ChainDecisionProvenance {
	if prov == nil {
		return nil
	}
	cp := *prov
	if prov.Deciding != nil {
		d := *prov.Deciding
		cp.Deciding = &d
	}
	if prov.Comparison != nil {
		c := *prov.Comparison
		if prov.Comparison.Floor != nil {
			f := *prov.Comparison.Floor
			c.Floor = &f
		}
		cp.Comparison = &c
	}
	if prov.Unexecuted != nil {
		cp.Unexecuted = slices.Clone(prov.Unexecuted)
	}
	if prov.Steps != nil {
		cp.Steps = make([]messagepolicy.ChainDecisionStepTrace, len(prov.Steps))
		for i, st := range prov.Steps {
			stCp := st
			if st.Role == messagepolicy.StepRoleJudgment {
				stCp.CacheHit = true
				if st.EvalID != "" && st.EvalID == primaryEvalID && secondaryEvalID != "" {
					stCp.EvalID = secondaryEvalID
					if stCp.SourceEvalID == "" {
						stCp.SourceEvalID = primaryEvalID
					}
				} else if st.EvalID != "" && stCp.SourceEvalID == "" {
					stCp.SourceEvalID = st.EvalID
				}
			}
			cp.Steps[i] = stCp
		}
	}
	return &cp
}
