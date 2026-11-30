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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	s1spec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

// SyntheticMetricValue accepts either a bare JSON number (e.g. 0.92) or a
// metric object ({"value": 0.92, ...}) in sample.step_judgments.
type SyntheticMetricValue struct {
	Value float64
}

func (m *SyntheticMetricValue) UnmarshalJSON(data []byte) error {
	var f float64
	if err := json.Unmarshal(data, &f); err == nil {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return errors.New("metric value must be finite")
		}
		m.Value = f
		return nil
	}
	var obj struct {
		Value *float64 `json:"value"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return err
	}
	if obj.Value == nil || math.IsNaN(*obj.Value) || math.IsInf(*obj.Value, 0) {
		return errors.New("metric object requires a finite numeric value")
	}
	m.Value = *obj.Value
	return nil
}

// SyntheticStepAnswer represents one question answer supplied in
// sample.step_judgments.<step_id>.answers.<question_id> (P4+P5 §1.5).
type SyntheticStepAnswer struct {
	Status        string                          `json:"status,omitempty"`
	Bool          *bool                           `json:"bool,omitempty"`
	Choice        *string                         `json:"choice,omitempty"`
	Metrics       map[string]SyntheticMetricValue `json:"metrics,omitempty"`
	NativeMetrics map[string]SyntheticMetricValue `json:"native_metrics,omitempty"`
}

// SyntheticStepJudgment is the authoring /test format for one entry in
// sample.step_judgments.<step_id> (P4+P5 §1.5).
type SyntheticStepJudgment struct {
	Flags   map[string]bool                `json:"flags,omitempty"`
	Labels  map[string]string              `json:"labels,omitempty"`
	Answers map[string]SyntheticStepAnswer `json:"answers,omitempty"`
}

// ParseSyntheticStepJudgments validates sample.step_judgments against the
// effective chain steps and converts each entry into an immutable
// *systemone.Evaluation (P4+P5 §1.5, §2.6).
//
// Any step ID that does not name a judgment step of the effective chain, or
// any malformed entry, returns a 400 ValidationError with field
// "sample.step_judgments.<step_id>".
func ParseSyntheticStepJudgments(
	steps []ChainStepInput,
	raw map[string]json.RawMessage,
) (map[string]*systemone.Evaluation, *ValidationError) {
	if len(raw) == 0 {
		return nil, nil
	}
	judgmentSteps := make(map[string]ChainStepInput)
	for _, st := range steps {
		if st.Role == StepRoleJudgment {
			judgmentSteps[st.ID] = st
		}
	}

	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	out := make(map[string]*systemone.Evaluation, len(raw))
	for _, stepID := range keys {
		field := "sample.step_judgments." + stepID
		if _, ok := judgmentSteps[stepID]; !ok {
			return nil, &ValidationError{
				Code:    ErrCodeValidation,
				Field:   field,
				Message: fmt.Sprintf("step %q is not a judgment step of the effective chain", stepID),
			}
		}
		entryRaw := bytes.TrimSpace(raw[stepID])
		if len(entryRaw) == 0 || bytes.Equal(entryRaw, []byte("null")) {
			return nil, &ValidationError{
				Code:    ErrCodeValidation,
				Field:   field,
				Message: "synthetic step judgment must be a JSON object",
			}
		}
		var sj SyntheticStepJudgment
		dec := json.NewDecoder(bytes.NewReader(entryRaw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&sj); err != nil {
			return nil, &ValidationError{
				Code:    ErrCodeValidation,
				Field:   field,
				Message: fmt.Sprintf("invalid synthetic step judgment: %v", err),
				Cause:   err,
			}
		}

		answers := make(map[string]systemone.AnswerRecord, len(sj.Answers)+len(sj.Flags)+len(sj.Labels))
		for qID, a := range sj.Answers {
			if strings.TrimSpace(qID) == "" {
				return nil, &ValidationError{
					Code:    ErrCodeValidation,
					Field:   field,
					Message: "answer question id must not be empty",
				}
			}
			status := strings.TrimSpace(a.Status)
			if status == "" {
				status = provider.AnswerStatusAnswered
			}
			switch status {
			case provider.AnswerStatusAnswered, provider.AnswerStatusRefused, provider.AnswerStatusAbstained:
			default:
				return nil, &ValidationError{
					Code:    ErrCodeValidation,
					Field:   field,
					Message: fmt.Sprintf("invalid answer status %q for question %q", status, qID),
				}
			}
			if a.Bool != nil && a.Choice != nil {
				return nil, &ValidationError{
					Code:    ErrCodeValidation,
					Field:   field,
					Message: fmt.Sprintf("answer for question %q cannot set both bool and choice", qID),
				}
			}
			rec := systemone.AnswerRecord{
				QuestionID: qID,
				Status:     status,
				Abstained:  status == provider.AnswerStatusAbstained,
			}
			if a.Bool != nil {
				b := *a.Bool
				rec.Primitive = s1spec.PrimitiveBinary
				rec.Bool = &b
			}
			if a.Choice != nil {
				c := *a.Choice
				rec.Primitive = s1spec.PrimitiveChoice
				rec.Choice = &c
			}
			if len(a.Metrics) > 0 {
				rec.Metrics = make(map[string]provider.Metric, len(a.Metrics))
				for mName, mVal := range a.Metrics {
					rec.Metrics[mName] = provider.Metric{Value: mVal.Value}
				}
			}
			if len(a.NativeMetrics) > 0 {
				rec.NativeMetrics = make(map[string]provider.Metric, len(a.NativeMetrics))
				for mName, mVal := range a.NativeMetrics {
					rec.NativeMetrics[mName] = provider.Metric{Value: mVal.Value}
				}
			}
			answers[qID] = rec
		}

		// Populate flags/labels into Answers for any question not already present
		// so ExtractJudgments(eval) exposes chain.<step_id>.flags and .labels.
		for k, v := range sj.Flags {
			if _, exists := answers[k]; exists {
				continue
			}
			b := v
			answers[k] = systemone.AnswerRecord{
				QuestionID: k,
				Primitive:  s1spec.PrimitiveBinary,
				Status:     provider.AnswerStatusAnswered,
				Bool:       &b,
			}
		}
		for k, v := range sj.Labels {
			if _, exists := answers[k]; exists {
				continue
			}
			c := v
			answers[k] = systemone.AnswerRecord{
				QuestionID: k,
				Primitive:  s1spec.PrimitiveChoice,
				Status:     provider.AnswerStatusAnswered,
				Choice:     &c,
			}
		}

		out[stepID] = &systemone.Evaluation{
			EvalID: "synthetic-" + stepID,
			Rule: systemone.RuleRef{
				Dialect:  SyntheticDialectName,
				Consumer: TestConsumerName,
			},
			Class:   systemone.ClassSuccess,
			Answers: answers,
		}
	}

	return out, nil
}

// syntheticSystemOneDialect is a consumer-local IO dialect registered on the
// Evaluator's ruleengine.Engine and admitted EXCLUSIVELY for TestConsumerName
// ("message_policy_test"), never for ConsumerName ("message_policy") or
// triggers (P4+P5 §1.5). It never invokes any provider or reads credentials.
type syntheticSystemOneDialect struct{}

var _ ruleengine.Dialect = (*syntheticSystemOneDialect)(nil)

type compiledSyntheticJudgment struct {
	eval *systemone.Evaluation
}

func (d *syntheticSystemOneDialect) Name() string { return SyntheticDialectName }

func (d *syntheticSystemOneDialect) Declares() ruleengine.Capabilities {
	failReasons := provider.AllFailReasons()
	traceReasons := make([]string, 0, len(failReasons)+3)
	traceReasons = append(traceReasons, systemone.ReasonDialectDisabled, provider.UncertainAbstained, provider.UncertainTie)
	for _, r := range failReasons {
		traceReasons = append(traceReasons, string(r))
	}
	return ruleengine.Capabilities{
		PerformsIO:   true,
		MaxEvalTime:  5 * time.Second,
		ResultKinds:  []ruleengine.Kind{ruleengine.KindJudgment},
		TraceReasons: traceReasons,
		TraceFields: []ruleengine.TraceField{
			{Name: "synthetic", Kind: ruleengine.TraceFieldBool},
		},
		CopyDetail: func(v any) any {
			ev, ok := v.(*systemone.Evaluation)
			if !ok || ev == nil {
				return nil
			}
			return systemone.CloneEvaluation(ev)
		},
	}
}

func (d *syntheticSystemOneDialect) Compile(_ context.Context, rule string, kind ruleengine.Kind, env ruleengine.EnvironmentRef) (ruleengine.Compiled, error) {
	if kind != ruleengine.KindJudgment {
		return ruleengine.Compiled{}, fmt.Errorf("system_one_synthetic: unsupported kind %q", kind)
	}
	var eval systemone.Evaluation
	if err := json.Unmarshal([]byte(rule), &eval); err != nil {
		return ruleengine.Compiled{}, fmt.Errorf("system_one_synthetic: decode evaluation: %w", err)
	}
	sum := sha256.Sum256([]byte(rule))
	progID := "synth:" + hex.EncodeToString(sum[:])
	return ruleengine.NewCompiledWithIdentity(
		strings.TrimSpace(env.Consumer),
		SyntheticDialectName,
		ruleengine.KindJudgment,
		progID,
		&compiledSyntheticJudgment{eval: systemone.CloneEvaluation(&eval)},
	), nil
}

func (d *syntheticSystemOneDialect) Evaluate(_ context.Context, c ruleengine.Compiled, _ ruleengine.Input, _ ruleengine.Budget) (ruleengine.Decision, error) {
	prog, ok := c.Rep().(*compiledSyntheticJudgment)
	if !ok || prog == nil || prog.eval == nil {
		return ruleengine.Decision{}, &ruleengine.FailedError{
			Reason: string(provider.FailInternal),
			Cause:  errors.New("system_one_synthetic: invalid compiled handle"),
		}
	}
	cp := systemone.CloneEvaluation(prog.eval)
	prov := ruleengine.NewTraceProvenance(map[string]any{"synthetic": true})
	switch cp.Class {
	case systemone.ClassUncertain:
		return ruleengine.Decision{Kind: c.Kind(), Detail: cp, Provenance: prov}, &ruleengine.UncertainError{
			Reason: cp.Reason,
			Cause:  &systemone.EvaluationError{Eval: cp},
		}
	case systemone.ClassFailed:
		return ruleengine.Decision{Kind: c.Kind(), Detail: cp, Provenance: prov}, &ruleengine.FailedError{
			Reason: cp.Reason,
			Cause:  &systemone.EvaluationError{Eval: cp},
		}
	default:
		return ruleengine.Decision{
			Kind:       c.Kind(),
			Detail:     cp,
			Provenance: prov,
		}, nil
	}
}
