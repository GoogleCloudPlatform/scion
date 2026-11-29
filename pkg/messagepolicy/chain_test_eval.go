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

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
)

// EvaluateChainTest compiles each CEL step without populating the runtime LRU
// cache (SP1 §1.3 L21, §1.6) and evaluates a CEL-only ordered rule chain
// through the shared runCELChain scaffold. Used by the policy /test endpoint so
// transient authoring tests do not churn the runtime cache.
func (e *Evaluator) EvaluateChainTest(
	ctx context.Context,
	steps []ChainStepInput,
	chainRejectReason string,
	chainRejectRemediation string,
	facts Facts,
	opts ...EvalOption,
) Classification {
	ctx, cfg, preErr := prepareCELChainEval(ctx, ChainSourceAuthored, opts)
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

	return e.runCELChain(
		ctx,
		steps,
		elements,
		ruleengine.NoopEnricher{},
		nil,
		ChainSourceAuthored,
		chainRejectReason,
		chainRejectRemediation,
		facts,
		cfg,
	)
}
