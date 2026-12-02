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

package systemone

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
)

var _ ruleengine.BatchDialect = (*Dialect)(nil)

const batchPlanLookupTimeout = 100 * time.Millisecond

// BatchCompatKey returns a canonical compatibility key for c computed on its
// deterministically resolved, attested, non-reverted instance configuration,
// or "" when c is ineligible for batching (A2 §2, A2.1 §9.4).
func (d *Dialect) BatchCompatKey(c ruleengine.Compiled) string {
	if !d.isEnabled() {
		return ""
	}
	rt := d.resolveRuntime()
	if rt == nil {
		return ""
	}
	prog, ok := c.Rep().(*compiledRule)
	if !ok || prog == nil || prog.compiled == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), batchPlanLookupTimeout)
	defer cancel()
	cfg, ok := rt.ResolveBatchConfig(ctx, prog.compiled)
	if !ok {
		return ""
	}
	return cfg.CompatKey
}

// Questions reports how many questions c contributes to a batched request (A2 §2).
func (d *Dialect) Questions(c ruleengine.Compiled) int {
	prog, ok := c.Rep().(*compiledRule)
	if !ok || prog == nil || prog.compiled == nil {
		return 0
	}
	return len(prog.compiled.Spec.Questions)
}

// QuestionLimit reports the effective batch-union question cap for c's
// resolved, attested, non-reverted configuration via provider.UnionQuestionLimit,
// or 0 when ineligible (Part K C1).
func (d *Dialect) QuestionLimit(c ruleengine.Compiled) int {
	if !d.isEnabled() {
		return 0
	}
	rt := d.resolveRuntime()
	if rt == nil {
		return 0
	}
	prog, ok := c.Rep().(*compiledRule)
	if !ok || prog == nil || prog.compiled == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), batchPlanLookupTimeout)
	defer cancel()
	cfg, ok := rt.ResolveBatchConfig(ctx, prog.compiled)
	if !ok {
		return 0
	}
	return cfg.QuestionLimit
}

// EvaluateBatch evaluates req.Items in a single System One provider call via
// Runtime.EvaluateBatch, returning singleton-identical per-item outcomes and
// mapping pre-flight runtime.ErrBatchTooLarge to ruleengine.ErrBatchTooLarge
// before any outbound provider call (A2 §2–§6, A2.1 §9, C2/I-1, C3/N2, Part I (B)(ii)).
func (d *Dialect) EvaluateBatch(ctx context.Context, req ruleengine.BatchRequest, budget ruleengine.Budget) (ruleengine.BatchResult, error) {
	if !d.isEnabled() {
		consumer := ""
		if len(req.Items) > 0 {
			consumer = req.Items[0].Compiled.Consumer()
		}
		return ruleengine.BatchResult{}, &ruleengine.FailedError{
			Reason: ReasonDialectDisabled,
			Cause: &ruleengine.UnsupportedDialectError{
				Dialect:  DialectName,
				Consumer: consumer,
				Reason:   ruleengine.ReasonUnknownDialect,
			},
		}
	}
	if len(req.Items) == 0 {
		return ruleengine.BatchResult{}, nil
	}

	start := time.Now()
	rt := d.resolveRuntime()
	if rt == nil {
		return d.failedInternalBatch(req.Items, start), nil
	}

	batchItems := make([]runtime.BatchEvalItem, len(req.Items))
	var leaderProjectID string

	for i, it := range req.Items {
		prog, ok := it.Compiled.Rep().(*compiledRule)
		if !ok || prog == nil || prog.compiled == nil {
			return d.failedInternalBatch(req.Items, start), nil
		}
		var (
			soInput Input
			meta    evalContextMeta
		)
		switch p := it.Input.Payload.(type) {
		case Input:
			soInput = p
		case Request:
			soInput = p.Input
			meta = evalContextMeta{
				projectID: strings.TrimSpace(p.ProjectID),
				ruleID:    strings.TrimSpace(p.RuleID),
				revision:  p.Revision,
			}
			if p.ElementIndex != nil {
				idx := *p.ElementIndex
				meta.elementIndex = &idx
			}
		default:
			return d.failedInternalBatch(req.Items, start), nil
		}
		if i == 0 {
			leaderProjectID = meta.projectID
		}
		batchItems[i] = runtime.BatchEvalItem{
			Compiled: prog.compiled,
			Input:    soInput,
			Opts: runtime.EvalOptions{
				Consumer:             it.Compiled.Consumer(),
				RuleID:               meta.ruleID,
				Revision:             meta.revision,
				ElementIndex:         meta.elementIndex,
				ProjectID:            meta.projectID,
				RequireProject:       true,
				EngineMaxEvalTime:    budget.MaxEvalTime,
				EngineDeadlineMargin: ruleengine.EngineDeadlineMargin(budget.MaxEvalTime),
			},
			QuestionIDs: append([]string(nil), it.QuestionIDs...),
		}
	}

	evalCtx := ctx
	if leaderProjectID != "" {
		evalCtx = runtime.WithEvalProjectID(ctx, leaderProjectID)
	}

	outcomes, err := rt.EvaluateBatch(evalCtx, batchItems)
	if err != nil {
		if errors.Is(err, runtime.ErrBatchTooLarge) {
			return ruleengine.BatchResult{}, ruleengine.ErrBatchTooLarge
		}
		return ruleengine.BatchResult{}, err
	}

	resItems := make([]ruleengine.BatchItemResult, len(outcomes))
	var reqProv *ruleengine.TraceProvenance

	for i, out := range outcomes {
		reqItem := req.Items[i]
		if i == 0 && out.Decision.Eval != nil {
			reqProv = ProjectTraceProvenance(out.Decision.Eval)
		}
		if out.Err == nil {
			resItems[i] = ruleengine.BatchItemResult{
				QuestionIDs: append([]string(nil), reqItem.QuestionIDs...),
				AnsweredIDs: append([]string(nil), out.AnsweredIDs...),
				Decision: ruleengine.Decision{
					Kind:       reqItem.Compiled.Kind(),
					Bool:       out.Decision.Bool,
					String:     out.Decision.String,
					Detail:     out.Decision.Eval,
					Provenance: ProjectTraceProvenance(out.Decision.Eval),
				},
			}
			continue
		}

		eval, hasEval := EvaluationFrom(out.Err)
		if !hasEval || eval == nil {
			prog, _ := reqItem.Compiled.Rep().(*compiledRule)
			dec, fErr := failedInternalDecision(prog, reqItem.Compiled.Consumer(), reqItem.Compiled.Kind(), start, evalContextMeta{})
			resItems[i] = ruleengine.BatchItemResult{
				QuestionIDs: append([]string(nil), reqItem.QuestionIDs...),
				AnsweredIDs: append([]string(nil), out.AnsweredIDs...),
				Decision:    dec,
				Err:         fErr,
			}
			continue
		}

		evalErr := &EvaluationError{Eval: eval}
		var itemErr error
		if eval.Class == ClassUncertain {
			itemErr = &ruleengine.UncertainError{
				Reason: eval.Reason,
				Cause:  evalErr,
			}
		} else {
			itemErr = &ruleengine.FailedError{
				Reason: eval.Reason,
				Cause:  evalErr,
			}
		}
		resItems[i] = ruleengine.BatchItemResult{
			QuestionIDs: append([]string(nil), reqItem.QuestionIDs...),
			AnsweredIDs: append([]string(nil), out.AnsweredIDs...),
			Decision: ruleengine.Decision{
				Kind:   reqItem.Compiled.Kind(),
				Detail: eval,
			},
			Err: itemErr,
		}
	}

	return ruleengine.BatchResult{
		Items:      resItems,
		Provenance: reqProv,
	}, nil
}

func (d *Dialect) failedInternalBatch(items []ruleengine.BatchItem, start time.Time) ruleengine.BatchResult {
	resItems := make([]ruleengine.BatchItemResult, len(items))
	for i, it := range items {
		prog, _ := it.Compiled.Rep().(*compiledRule)
		dec, err := failedInternalDecision(prog, it.Compiled.Consumer(), it.Compiled.Kind(), start, evalContextMeta{})
		resItems[i] = ruleengine.BatchItemResult{
			QuestionIDs: append([]string(nil), it.QuestionIDs...),
			Decision:    dec,
			Err:         err,
		}
	}
	return ruleengine.BatchResult{Items: resItems}
}
