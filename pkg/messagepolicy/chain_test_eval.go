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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
)

// EvaluateChainTest compiles each CEL step without populating the runtime LRU
// cache (SP1 §1.3 L21, §1.6) and evaluates a P1 CEL-only ordered rule chain
// through ruleengine.ChainRun. Used by the policy /test endpoint so transient
// authoring tests do not churn the runtime cache.
func (e *Evaluator) EvaluateChainTest(
	ctx context.Context,
	steps []ChainStepInput,
	chainRejectReason string,
	chainRejectRemediation string,
	facts Facts,
	opts ...EvalOption,
) Classification {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		cls := ClassifyError(&ruleengine.FailedError{Reason: celengine.ReasonCanceled, Cause: err})
		cls.ChainProvenance = NewPreRunChainProvenance(string(ruleengine.StepClassCanceled), cls.Reason)
		return cls
	}
	if !IsP1ChainSupported(steps) {
		return Classification{
			Class:           ClassFailed,
			Reason:          ReasonChainUnsupported,
			ChainProvenance: NewPreRunChainProvenance("", ReasonChainUnsupported),
		}
	}
	cfg := applyEvalOpts(opts)
	if cfg.tracker != nil && cfg.tracker.Exhausted() {
		cls := ClassifyError(ruleengine.ErrBudgetExhausted)
		cls.ChainProvenance = NewPreRunChainProvenance(string(ruleengine.StepClassBudget), cls.Reason)
		return cls
	}

	elements := make([]ruleengine.ChainElement, len(steps))
	for i, st := range steps {
		compileStart := time.Now()
		compiled, err := e.CompileChainStep(ctx, st.Expr)
		if cfg.tracker != nil {
			cfg.tracker.Charge(time.Since(compileStart))
		}
		if err != nil {
			cls := ClassifyError(err)
			cls.ChainProvenance = NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
			return cls
		}
		elements[i] = ruleengine.ChainElement{
			Index:    i,
			Dialect:  ruleengine.DialectCEL,
			Kind:     ruleengine.KindFilter,
			Compiled: compiled,
			Role:     st.Role,
		}
	}

	stepPolicy := func(out ruleengine.StepOutcome) ruleengine.Control {
		if out.Index < 0 || out.Index >= len(steps) {
			return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}
		}
		role := steps[out.Index].Role
		switch out.Class {
		case ruleengine.StepClassPass:
			switch role {
			case StepRoleGuard:
				return ruleengine.Control{Stop: false}
			case StepRoleViolation:
				return ruleengine.Control{Stop: true, Verdict: ChainVerdictReject}
			default:
				return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}
			}
		case ruleengine.StepClassFail:
			switch role {
			case StepRoleGuard:
				return ruleengine.Control{Stop: true, Verdict: ChainVerdictSkipPolicy}
			case StepRoleViolation:
				return ruleengine.Control{Stop: false}
			default:
				return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}
			}
		default:
			return ruleengine.Control{Stop: true, Verdict: ChainVerdictError}
		}
	}

	inlineDom := ruleengine.Domain{
		Ctx: ctx,
		Budget: ruleengine.Budget{
			MaxEvalTime: cfg.maxEvalTime,
			Tracker:     cfg.tracker,
		},
	}
	ioDom := ruleengine.Domain{
		Ctx: ctx,
	}

	act := NewChainBaseActivation(facts)
	run, err := e.engine.NewChainRun(
		ruleengine.ChainDomains{Inline: inlineDom, IO: ioDom},
		ruleengine.Chain{Elements: elements},
		ruleengine.Input{Activation: act.Map()},
		ruleengine.ChainLimits{
			MaxElements:   MaxChainSteps,
			MaxTraceBytes: 16 * 1024,
		},
		stepPolicy,
		ruleengine.NoopEnricher{},
		nil,
	)
	if err != nil {
		cls := ClassifyError(err)
		cls.ChainProvenance = NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
		return cls
	}

	return driveChainRun(run, steps, chainRejectReason, chainRejectRemediation)
}
