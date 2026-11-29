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
	"encoding/json"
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
// It shares NewChainRun, makeChainStepPolicyWithRecorder, chainEnricher,
// ChainDomains, ChainLimits, and classifyChainResultWithMeta with the gate.
// Only the uncached compile, no grouping, and TestConsumerName for synthetic
// steps differ. Unreached live steps never yield a PendingStep and never cause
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

	evalCtx := ctx
	if projectID != "" && systemone.ProjectIDFromContext(evalCtx) == "" {
		evalCtx = systemone.WithProjectID(evalCtx, projectID)
	}

	elements := make([]ruleengine.ChainElement, len(steps))
	for i, st := range steps {
		switch st.Role {
		case StepRoleGuard, StepRoleViolation:
			compileStart := time.Now()
			compiled, err := e.CompileChainStep(evalCtx, st.Expr)
			if cfg.tracker != nil {
				cfg.tracker.Charge(time.Since(compileStart))
			}
			if err != nil {
				cls := ClassifyError(err)
				prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
				prov.Digest = digest
				cls.ChainProvenance = prov
				return cls
			}
			elements[i] = ruleengine.ChainElement{
				Index:    i,
				Dialect:  ruleengine.DialectCEL,
				Kind:     ruleengine.KindFilter,
				Compiled: compiled,
				Role:     st.Role,
			}

		case StepRoleJudgment:
			if synthEval, isSynth := syntheticJudgments[st.ID]; isSynth && synthEval != nil {
				rawEval, mErr := json.Marshal(synthEval)
				if mErr != nil {
					cls := ClassifyError(mErr)
					prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
					prov.Digest = digest
					cls.ChainProvenance = prov
					return cls
				}
				compiled, cErr := e.engine.Compile(
					evalCtx,
					SyntheticDialectName,
					string(rawEval),
					ruleengine.KindJudgment,
					ruleengine.EnvironmentRef{
						Consumer: TestConsumerName,
						Name:     EnvironmentName,
					},
				)
				if cErr != nil {
					cls := ClassifyError(cErr)
					prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
					prov.Digest = digest
					cls.ChainProvenance = prov
					return cls
				}
				elements[i] = ruleengine.ChainElement{
					Index:    i,
					Dialect:  SyntheticDialectName,
					Kind:     ruleengine.KindJudgment,
					Compiled: compiled,
					Role:     st.Role,
				}
			} else {
				compiled, cErr := e.CompileChainJudgment(evalCtx, string(st.SystemOne))
				if cErr != nil {
					return e.classifyChainCompileErr(cErr, digest)
				}
				elements[i] = ruleengine.ChainElement{
					Index:    i,
					Dialect:  systemone.DialectName,
					Kind:     ruleengine.KindJudgment,
					Compiled: compiled,
					Role:     st.Role,
				}
			}
		}
	}

	if soBudget <= 0 {
		soBudget = DefaultSystemOneSendBudget
	}
	inlineDom := ruleengine.Domain{
		Ctx: evalCtx,
		Budget: ruleengine.Budget{
			MaxEvalTime: cfg.maxEvalTime,
			Tracker:     cfg.tracker,
		},
	}
	ioDom := ruleengine.Domain{
		Ctx: evalCtx,
		Budget: ruleengine.Budget{
			MaxEvalTime: soBudget,
		},
	}

	act := NewChainBaseActivation(facts)
	rec := newStepPolicyRecorder()
	req := systemone.Request{
		Input:     BuildSystemOneInput(facts),
		ProjectID: projectID,
	}

	run, err := e.engine.NewChainRun(
		ruleengine.ChainDomains{Inline: inlineDom, IO: ioDom},
		ruleengine.Chain{Elements: elements},
		ruleengine.Input{
			Activation: act.Map(),
			Payload:    req,
		},
		ruleengine.ChainLimits{
			MaxElements:   MaxChainSteps,
			MaxTraceBytes: MaxChainTraceBytes,
		},
		makeChainStepPolicyWithRecorder(steps, rec),
		chainEnricher{steps: steps},
		nil,
	)
	if err != nil {
		cls := ClassifyError(err)
		prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
		prov.Digest = digest
		cls.ChainProvenance = prov
		return cls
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
