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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
)

// EvaluateChainTest compiles each CEL step without populating the runtime LRU
// cache (SP1 §1.3 L21, §1.6) and evaluates a CEL-only ordered rule chain
// through the shared ChainRun scaffold. Used by the policy /test endpoint so
// transient authoring tests do not churn the runtime cache.
func (e *Evaluator) EvaluateChainTest(
	ctx context.Context,
	steps []ChainStepInput,
	chainRejectReason string,
	chainRejectRemediation string,
	facts Facts,
	opts ...EvalOption,
) Classification {
	ctx, _, preErr := prepareCELChainEval(ctx, ChainSourceAuthored, opts)
	if preErr != nil {
		return *preErr
	}
	if !IsCELChainSupported(steps) {
		return Classification{
			Class:           ClassFailed,
			Reason:          ReasonChainUnsupported,
			ChainProvenance: NewPreRunChainProvenance("", ReasonChainUnsupported),
		}
	}
	return e.EvaluateChainTestWithJudgments(
		ctx,
		steps,
		chainRejectReason,
		chainRejectRemediation,
		"",
		facts,
		nil,
		opts,
		DefaultSystemOneSendBudget,
	)
}

// EvaluateChainTestWithJudgments evaluates an ordered rule chain for /test
// with optional per-step synthetic judgments (keyed by step ID) and live
// judgment steps for any judgment step without a synthetic entry (P4+P5 §1.5).
//
// It shares the gate's ONE shared soCtx timeout semantics, newPolicyChainRun
// element/ChainRun builder, StepPolicy, chainEnricher, ChainDomains,
// ChainLimits, and classifyChainResultWithMeta (Review R1). Only the uncached
// compile mode, disabled grouping, and TestConsumerName for synthetic steps
// differ. Unreached live steps never yield a PendingStep and never cause
// provider I/O.
func (e *Evaluator) EvaluateChainTestWithJudgments(
	ctx context.Context,
	steps []ChainStepInput,
	chainRejectReason string,
	chainRejectRemediation string,
	projectID string,
	facts Facts,
	syntheticJudgments map[string]*systemone.Evaluation,
	celOpts []EvalOption,
	soBudget time.Duration,
) Classification {
	ctx, cfg, preErr := prepareCELChainEval(ctx, ChainSourceAuthored, celOpts)
	if preErr != nil {
		return *preErr
	}
	digest, _ := ComputeChainDigest(chainStepSpecsFromInputs(steps), chainRejectReason, chainRejectRemediation)
	if !IsChainSupported(steps) {
		prov := NewPreRunChainProvenance("", ReasonChainUnsupported)
		prov.Digest = digest
		return Classification{
			Class:           ClassFailed,
			Reason:          ReasonChainUnsupported,
			ChainProvenance: prov,
		}
	}

	if soBudget <= 0 {
		soBudget = DefaultSystemOneSendBudget
	}
	// Share the gate's ONE shared soCtx deadline across all steps in the chain
	// (Review R1): a 2-judgment chain whose cumulative time exceeds soBudget
	// cancels on step 2 identically to the gate.
	soCtx := ctx
	if ChainHasJudgmentSteps(steps) {
		var soCancel context.CancelFunc
		soCtx, soCancel = context.WithTimeout(ctx, soBudget)
		defer soCancel()
	}
	if projectID != "" && systemone.ProjectIDFromContext(soCtx) == "" {
		soCtx = systemone.WithProjectID(soCtx, projectID)
	}

	baseReq := systemone.Request{
		Input:     BuildSystemOneInput(facts),
		ProjectID: projectID,
	}
	keyCfg := GroupKeyConfig{
		Consumer:     ConsumerName,
		Dialect:      systemone.DialectName,
		AllowlistRef: projectID,
		MaxEvalTime:  soBudget,
	}
	run, rec, preCls := e.newPolicyChainRun(soCtx, chainRunBuildOptions{
		steps:              steps,
		rejectReason:       chainRejectReason,
		rejectRemediation:  chainRejectRemediation,
		digest:             digest,
		projectID:          projectID,
		facts:              facts,
		baseAct:            NewChainBaseActivation(facts).Map(),
		baseReq:            baseReq,
		keyCfg:             keyCfg,
		admittedInputKey:   AdmittedInputKey(baseReq, keyCfg),
		celTracker:         cfg.tracker,
		celMaxEvalTime:     cfg.maxEvalTime,
		soBudget:           soBudget,
		useCachedCEL:       false,
		enableGrouping:     false,
		syntheticJudgments: syntheticJudgments,
	})
	if preCls != nil {
		return *preCls
	}

	// Drive the run through Next() -> EvaluatePending() -> Resume() (no grouping in /test).
	for {
		_, pending, done, nextErr := run.Next()
		if nextErr != nil {
			cls := ClassifyError(nextErr)
			prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
			prov.Digest = digest
			cls.ChainProvenance = prov
			return cls
		}
		if pending != nil {
			_ = e.engine.EvaluatePending(pending)
			ctrl, resumeErr := run.Resume()
			if resumeErr != nil {
				cls := ClassifyError(errors.Join(errors.New("messagepolicy: chain test resume error"), resumeErr))
				prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
				prov.Digest = digest
				cls.ChainProvenance = prov
				return cls
			}
			if ctrl.Stop {
				break
			}
			continue
		}
		if done {
			break
		}
	}

	res, _ := run.Result()
	return classifyChainResultWithMeta(res, steps, rec, nil, "", 0, ChainSourceAuthored, digest, chainRejectReason, chainRejectRemediation)
}
