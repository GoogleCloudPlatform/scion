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
	"fmt"
	"math"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	s1spec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

// ErrCodeInvalidVerdictMapping is the 400 authoring error code for invalid
// verdict_mapping definitions on judgment steps (P4+P5 §1.1, §2.6).
const ErrCodeInvalidVerdictMapping = "invalid_verdict_mapping"

// Valid verdict_mapping operators and verdicts (P4+P5 §1.1, §2.7).
var (
	VerdictMappingOps      = []string{">=", ">", "<=", "<"}
	VerdictMappingVerdicts = []string{ChainVerdictReject, ChainVerdictSkipPolicy}
)

func isValidMappingOp(op string) bool {
	switch op {
	case ">=", ">", "<=", "<":
		return true
	default:
		return false
	}
}

func isValidMappingVerdict(v string) bool {
	return v == ChainVerdictReject || v == ChainVerdictSkipPolicy
}

func (e *Evaluator) validateChainJudgmentStep(
	ctx context.Context,
	fieldPrefix string,
	st ChainStepSpec,
	skipBindingValidation bool,
) error {
	if strings.TrimSpace(st.Expr) != "" {
		return &ValidationError{
			Code:    ErrCodeValidation,
			Field:   fieldPrefix + ".expr",
			Message: "expr is not allowed on judgment steps",
		}
	}

	rawS1 := strings.TrimSpace(string(st.SystemOne))
	if rawS1 == "" || rawS1 == "null" {
		return &ValidationError{
			Code:    ErrCodeValidation,
			Field:   fieldPrefix + ".system_one",
			Message: "system_one is required on judgment steps",
		}
	}
	if len(rawS1) > MaxSystemOneRuleBytes {
		return &ValidationError{
			Code:     ErrCodeInvalidRule,
			Field:    fieldPrefix + ".system_one",
			Category: string(s1spec.CategoryLimit),
			Message:  fmt.Sprintf("system_one length %d exceeds maximum %d bytes", len(rawS1), MaxSystemOneRuleBytes),
		}
	}

	if err := ValidateTemplate(fieldPrefix+".reason", st.Reason); err != nil {
		return err
	}
	if err := ValidateTemplate(fieldPrefix+".remediation", st.Remediation); err != nil {
		return err
	}

	var specCompiled *s1spec.Compiled
	if skipBindingValidation {
		contentEnv := SystemOneContentEnv()
		var s1Err error
		specCompiled, s1Err = s1spec.Compile([]byte(rawS1), s1spec.CompileOptions{
			Kind:        s1spec.Kind(KindJudgments),
			Environment: &contentEnv,
		})
		if s1Err != nil {
			return mapSystemOneValidationErr(fieldPrefix+".system_one", fieldPrefix+".dialect", s1Err)
		}
	} else {
		if !e.engine.Supports(ConsumerName, systemone.DialectName) {
			return &ValidationError{
				Code:     ErrCodeUnsupportedDialect,
				Field:    fieldPrefix + ".dialect",
				Category: ruleengine.ReasonDialectNotAllowed,
				Message:  "system_one dialect is not admitted for message_policy",
			}
		}
		compiled, s1Err := e.CompileSystemOne(ctx, rawS1)
		if s1Err != nil {
			return mapSystemOneValidationErr(fieldPrefix+".system_one", fieldPrefix+".dialect", s1Err)
		}
		var ok bool
		specCompiled, ok = systemone.CompiledSpec(compiled)
		if !ok || specCompiled == nil {
			return &ValidationError{
				Code:    ErrCodeInvalidRule,
				Field:   fieldPrefix + ".system_one",
				Message: "invalid compiled system_one rule",
			}
		}
	}

	if st.VerdictMapping != nil {
		if err := e.validateVerdictMapping(ctx, fieldPrefix+".verdict_mapping", st.VerdictMapping, specCompiled, skipBindingValidation); err != nil {
			return err
		}
	}
	return nil
}

func mapSystemOneValidationErr(ruleField, dialectField string, s1Err error) *ValidationError {
	if compErr, ok := s1spec.AsCompileError(s1Err); ok {
		code := ErrCodeInvalidRule
		if compErr.Category == s1spec.CategoryCapability {
			code = ErrCodeNotYetSupported
		}
		return &ValidationError{
			Code:     code,
			Field:    ruleField,
			Path:     compErr.Path,
			Message:  compErr.Message,
			Category: string(compErr.Category),
			Cause:    s1Err,
		}
	}
	var unsupErr *ruleengine.UnsupportedDialectError
	if errors.As(s1Err, &unsupErr) {
		return &ValidationError{
			Code:     ErrCodeUnsupportedDialect,
			Field:    dialectField,
			Message:  unsupErr.Error(),
			Category: unsupErr.Reason,
			Cause:    s1Err,
		}
	}
	return &ValidationError{
		Code:    ErrCodeInvalidRule,
		Field:   ruleField,
		Message: s1Err.Error(),
		Cause:   s1Err,
	}
}

func (e *Evaluator) eligibleCapabilitiesForSpec(ctx context.Context, compiled *s1spec.Compiled) ([]provider.Capabilities, error) {
	if e == nil || e.engine == nil || compiled == nil {
		return nil, nil
	}
	d, err := e.engine.DialectFor(ConsumerName, systemone.DialectName)
	if err != nil {
		return nil, err
	}
	soDialect, ok := d.(*systemone.Dialect)
	if !ok || soDialect == nil {
		return nil, nil
	}
	return soDialect.EligibleCapabilities(ctx, compiled)
}

func (e *Evaluator) validateVerdictMapping(
	ctx context.Context,
	fieldPrefix string,
	vm *VerdictMappingInput,
	compiled *s1spec.Compiled,
	skipBindingValidation bool,
) error {
	if vm == nil || compiled == nil {
		return nil
	}

	// 1. Question must exist in compiled spec.
	q, ok := compiled.Spec.QuestionByID(vm.Question)
	if !ok || q == nil {
		return &ValidationError{
			Code:    ErrCodeInvalidVerdictMapping,
			Field:   fieldPrefix + ".question",
			Message: fmt.Sprintf("verdict_mapping question %q does not exist in step system_one spec", vm.Question),
		}
	}

	// 2. answer_match (optional) must have exactly one of bool/choice matching the question primitive.
	if vm.AnswerMatch != nil {
		hasBool := vm.AnswerMatch.Bool != nil
		hasChoice := vm.AnswerMatch.Choice != ""
		if hasBool == hasChoice {
			return &ValidationError{
				Code:    ErrCodeInvalidVerdictMapping,
				Field:   fieldPrefix + ".answer_match",
				Message: "answer_match must specify exactly one of bool or choice",
			}
		}
		switch q.Type {
		case s1spec.PrimitiveBinary:
			if !hasBool {
				return &ValidationError{
					Code:    ErrCodeInvalidVerdictMapping,
					Field:   fieldPrefix + ".answer_match",
					Message: fmt.Sprintf("question %q is binary and requires answer_match.bool", q.ID),
				}
			}
		case s1spec.PrimitiveChoice:
			if !hasChoice {
				return &ValidationError{
					Code:    ErrCodeInvalidVerdictMapping,
					Field:   fieldPrefix + ".answer_match",
					Message: fmt.Sprintf("question %q is choice and requires answer_match.choice", q.ID),
				}
			}
			foundOpt := false
			for _, opt := range q.Options {
				if opt.ID == vm.AnswerMatch.Choice {
					foundOpt = true
					break
				}
			}
			if !foundOpt {
				for _, opt := range q.ExtraOptions {
					if opt.ID == vm.AnswerMatch.Choice {
						foundOpt = true
						break
					}
				}
			}
			if !foundOpt {
				return &ValidationError{
					Code:    ErrCodeInvalidVerdictMapping,
					Field:   fieldPrefix + ".answer_match",
					Message: fmt.Sprintf("answer_match.choice %q is not a declared option of question %q", vm.AnswerMatch.Choice, q.ID),
				}
			}
		default:
			return &ValidationError{
				Code:    ErrCodeInvalidVerdictMapping,
				Field:   fieldPrefix + ".answer_match",
				Message: fmt.Sprintf("question %q primitive %q does not support answer_match", q.ID, q.Type),
			}
		}
	}

	// 3. op & verdict must belong to their closed sets.
	if !isValidMappingOp(vm.Op) {
		return &ValidationError{
			Code:    ErrCodeInvalidVerdictMapping,
			Field:   fieldPrefix + ".op",
			Message: fmt.Sprintf("invalid verdict_mapping op %q (must be one of >=, >, <=, <)", vm.Op),
		}
	}
	if !isValidMappingVerdict(vm.Verdict) {
		return &ValidationError{
			Code:    ErrCodeInvalidVerdictMapping,
			Field:   fieldPrefix + ".verdict",
			Message: fmt.Sprintf("invalid verdict_mapping verdict %q (must be reject or skip_policy)", vm.Verdict),
		}
	}

	// Fetch eligible capabilities once when binding validation is active.
	var eligibleCaps []provider.Capabilities
	if !skipBindingValidation {
		var capErr error
		eligibleCaps, capErr = e.eligibleCapabilitiesForSpec(ctx, compiled)
		if capErr != nil {
			return &ValidationError{
				Code:    ErrCodeInvalidVerdictMapping,
				Field:   fieldPrefix + ".metric",
				Message: fmt.Sprintf("failed to inspect eligible instance capabilities: %v", capErr),
				Cause:   capErr,
			}
		}
	}

	// 4. metric + capability check + range.
	metricMin, metricMax, hasRange, err := validateMappingMetric(
		fieldPrefix+".metric",
		vm.Metric,
		eligibleCaps,
		skipBindingValidation,
	)
	if err != nil {
		return err
	}

	// 5. threshold within [min, max].
	if math.IsNaN(vm.Threshold) || math.IsInf(vm.Threshold, 0) {
		return &ValidationError{
			Code:    ErrCodeInvalidVerdictMapping,
			Field:   fieldPrefix + ".threshold",
			Message: "threshold must be a finite number",
		}
	}
	if hasRange && (vm.Threshold < metricMin || vm.Threshold > metricMax) {
		return &ValidationError{
			Code:    ErrCodeInvalidVerdictMapping,
			Field:   fieldPrefix + ".threshold",
			Message: fmt.Sprintf("threshold %v is outside metric %q range [%v, %v]", vm.Threshold, vm.Metric, metricMin, metricMax),
		}
	}

	// 6. Optional floor validation + C1 overlap check.
	if vm.Floor != nil {
		floorPrefix := fieldPrefix + ".floor"
		if !isValidMappingOp(vm.Floor.Op) {
			return &ValidationError{
				Code:    ErrCodeInvalidVerdictMapping,
				Field:   floorPrefix + ".op",
				Message: fmt.Sprintf("invalid floor op %q (must be one of >=, >, <=, <)", vm.Floor.Op),
			}
		}
		fMin, fMax, fHasRange, fErr := validateMappingMetric(
			floorPrefix+".metric",
			vm.Floor.Metric,
			eligibleCaps,
			skipBindingValidation,
		)
		if fErr != nil {
			return fErr
		}
		if math.IsNaN(vm.Floor.Value) || math.IsInf(vm.Floor.Value, 0) {
			return &ValidationError{
				Code:    ErrCodeInvalidVerdictMapping,
				Field:   floorPrefix + ".value",
				Message: "floor value must be a finite number",
			}
		}
		if fHasRange && (vm.Floor.Value < fMin || vm.Floor.Value > fMax) {
			return &ValidationError{
				Code:    ErrCodeInvalidVerdictMapping,
				Field:   floorPrefix + ".value",
				Message: fmt.Sprintf("floor value %v is outside metric %q range [%v, %v]", vm.Floor.Value, vm.Floor.Metric, fMin, fMax),
			}
		}
		if vm.Floor.Metric == vm.Metric {
			lo, hi := math.Inf(-1), math.Inf(1)
			if hasRange {
				lo, hi = metricMin, metricMax
			}
			if !metricIntervalsOverlap(lo, hi, vm.Op, vm.Threshold, vm.Floor.Op, vm.Floor.Value) {
				return &ValidationError{
					Code:    ErrCodeInvalidVerdictMapping,
					Field:   floorPrefix,
					Message: fmt.Sprintf("threshold (%s %v) and floor (%s %v) on metric %q have an empty intersection", vm.Op, vm.Threshold, vm.Floor.Op, vm.Floor.Value, vm.Metric),
				}
			}
		}
	}

	return nil
}

func validateMappingMetric(
	field string,
	metricName string,
	eligibleCaps []provider.Capabilities,
	skipBindingValidation bool,
) (minVal, maxVal float64, hasRange bool, err error) {
	name := strings.TrimSpace(metricName)
	if name == "" {
		return 0, 0, false, &ValidationError{
			Code:    ErrCodeInvalidVerdictMapping,
			Field:   field,
			Message: "metric is required",
		}
	}

	if decl, ok := systemone.LookupPortableMetricDecl(name); ok {
		if !skipBindingValidation && len(eligibleCaps) > 0 {
			for _, cap := range eligibleCaps {
				if !cap.ReturnsDistribution {
					return 0, 0, false, &ValidationError{
						Code:    ErrCodeInvalidVerdictMapping,
						Field:   field,
						Message: fmt.Sprintf("portable metric %q requires returns_distribution on every eligible instance", name),
					}
				}
			}
		}
		return decl.Min, decl.Max, true, nil
	}

	// Native metric.
	if skipBindingValidation {
		return 0, 0, false, nil
	}
	if len(eligibleCaps) == 0 {
		return 0, 0, false, &ValidationError{
			Code:    ErrCodeInvalidVerdictMapping,
			Field:   field,
			Message: fmt.Sprintf("metric %q is not a portable metric and no eligible instance declares it", name),
		}
	}

	rangeInit := false
	for _, cap := range eligibleCaps {
		var matched *provider.MetricDecl
		for i := range cap.NativeMetrics {
			if cap.NativeMetrics[i].Name == name {
				matched = &cap.NativeMetrics[i]
				break
			}
		}
		if matched == nil {
			return 0, 0, false, &ValidationError{
				Code:    ErrCodeInvalidVerdictMapping,
				Field:   field,
				Message: fmt.Sprintf("native metric %q is not declared by every eligible instance", name),
			}
		}
		if !rangeInit {
			minVal, maxVal = matched.Min, matched.Max
			rangeInit = true
		} else {
			if matched.Min > minVal {
				minVal = matched.Min
			}
			if matched.Max < maxVal {
				maxVal = matched.Max
			}
		}
	}
	return minVal, maxVal, rangeInit, nil
}

// metricIntervalsOverlap reports whether there exists x in [domainMin, domainMax]
// satisfying both (x op1 v1) and (x op2 v2) (P4+P5 §1.1 C1).
func metricIntervalsOverlap(domainMin, domainMax float64, op1 string, v1 float64, op2 string, v2 float64) bool {
	lo, loInc := domainMin, !math.IsInf(domainMin, -1)
	hi, hiInc := domainMax, !math.IsInf(domainMax, 1)

	applyConstraint := func(op string, v float64) {
		switch op {
		case ">=":
			if v > lo {
				lo, loInc = v, true
			}
		case ">":
			if v > lo || (v == lo && loInc) {
				lo, loInc = v, false
			}
		case "<=":
			if v < hi {
				hi, hiInc = v, true
			}
		case "<":
			if v < hi || (v == hi && hiInc) {
				hi, hiInc = v, false
			}
		}
	}
	applyConstraint(op1, v1)
	applyConstraint(op2, v2)

	if lo < hi {
		return true
	}
	return lo == hi && loInc && hiInc
}
