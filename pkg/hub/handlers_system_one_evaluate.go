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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	systemonemetrics "github.com/GoogleCloudPlatform/scion/pkg/systemone/metrics"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

const (
	// SystemOneEvaluateVersion is the v1 API version for
	// POST /api/v1/projects/{projectId}/system-one/evaluations (design §§4.3–4.4).
	SystemOneEvaluateVersion = 1

	// MaxSystemOneEvaluateBodyBytes bounds the HTTP request body (128 KiB, design §4.3).
	MaxSystemOneEvaluateBodyBytes = 128 * 1024

	// MaxSystemOneEvaluateRuleBytes bounds the submitted rule JSON (16 KiB,
	// matching MaxSystemOneRuleBytes; design §4.3).
	MaxSystemOneEvaluateRuleBytes = 16 * 1024

	// Error codes specific to standalone System One evaluation refusals (design §4.4).
	ErrCodeEvaluationNotEnabled            = "evaluation_not_enabled"
	ErrCodeUnsupportedVersion              = "unsupported_version"
	ErrCodeUnsupportedDialect              = "unsupported_dialect"
	ErrCodeInstanceRequired                = "instance_required"
	ErrCodeInstanceNotEnabledForEvaluation = "instance_not_enabled_for_evaluation"
	ErrCodeInputTooLarge                   = "input_too_large"
)

// SystemOneEvaluateRequest is the v1 request body for
// POST /api/v1/projects/{projectId}/system-one/evaluations (design §4.3).
type SystemOneEvaluateRequest struct {
	V         int                     `json:"v"`
	Rule      json.RawMessage         `json:"rule"`
	Kind      string                  `json:"kind,omitempty"`
	Input     *SystemOneEvaluateInput `json:"input,omitempty"`
	Instance  string                  `json:"instance,omitempty"`
	TimeoutMS int                     `json:"timeout_ms,omitempty"`
}

// SystemOneEvaluateInput carries the untrusted caller input fields bound into
// the evaluate@v1 content environment (input.text and input.json; design §4.2).
type SystemOneEvaluateInput struct {
	Text *string         `json:"text,omitempty"`
	JSON json.RawMessage `json:"json,omitempty"`
}

// SystemOneEvaluateResponse is the v1 response body returned with HTTP 200
// whenever an evaluation ran, regardless of its class (design §4.4).
//
// Security: never includes auth provenance (secret ref names/scope, SA email,
// quota project), provider_request_id, endpoint, or location.
type SystemOneEvaluateResponse struct {
	V           int                                `json:"v"`
	EvalID      string                             `json:"eval_id"`
	Class       string                             `json:"class"`
	Reason      string                             `json:"reason,omitempty"`
	Outcome     *SystemOneEvaluateOutcome          `json:"outcome,omitempty"`
	Answers     map[string]SystemOneEvaluateAnswer `json:"answers,omitempty"`
	Uncertainty []SystemOneEvaluateThresholdCheck  `json:"uncertainty,omitempty"`
	Usage       *systemoneprovider.Usage           `json:"usage"`
	Timing      SystemOneEvaluateTiming            `json:"timing"`
	Instance    SystemOneEvaluateInstance          `json:"instance"`
	Notes       []string                           `json:"notes,omitempty"`
	Input       SystemOneEvaluateInputFingerprint  `json:"input"`
}

// SystemOneEvaluateOutcome carries the projected ruleengine.Decision when
// Class == "success" (omitted otherwise).
type SystemOneEvaluateOutcome struct {
	Kind   string `json:"kind"`
	Bool   *bool  `json:"bool,omitempty"`
	String string `json:"string,omitempty"`
}

// SystemOneEvaluateAnswer is the per-question result projected into Response.Answers.
type SystemOneEvaluateAnswer struct {
	Primitive     string                             `json:"primitive"`
	Status        string                             `json:"status"`
	Required      bool                               `json:"required"`
	Bool          *bool                              `json:"bool,omitempty"`
	Choice        *string                            `json:"choice,omitempty"`
	Level         *string                            `json:"level,omitempty"`
	Distribution  map[string]float64                 `json:"distribution,omitempty"`
	Metrics       map[string]systemonemetrics.Metric `json:"metrics,omitempty"`
	NativeMetrics map[string]systemonemetrics.Metric `json:"native_metrics,omitempty"`
	Abstained     bool                               `json:"abstained,omitempty"`
	Tied          bool                               `json:"tied,omitempty"`
}

// SystemOneEvaluateThresholdCheck projects a runtime.ThresholdCheck into the v1 response.
type SystemOneEvaluateThresholdCheck struct {
	Question  string  `json:"question"`
	Metric    string  `json:"metric"`
	Unit      string  `json:"unit,omitempty"`
	Direction string  `json:"direction,omitempty"`
	Threshold float64 `json:"threshold"`
	Observed  float64 `json:"observed"`
	Crossed   bool    `json:"crossed"`
}

// SystemOneEvaluateTiming carries content-free timing metadata without
// provider_request_id, endpoint, or location.
type SystemOneEvaluateTiming struct {
	ElapsedMS int64                      `json:"elapsed_ms"`
	Attempts  []SystemOneEvaluateAttempt `json:"attempts,omitempty"`
}

// SystemOneEvaluateAttempt is the caller-safe projection of runtime.Attempt.
type SystemOneEvaluateAttempt struct {
	DurationMS int64  `json:"duration_ms"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason,omitempty"`
	Retries    int    `json:"retries"`
}

// SystemOneEvaluateInstance identifies the evaluated instance and model without
// exposing endpoint, location, or credential details.
type SystemOneEvaluateInstance struct {
	Name            string `json:"name,omitempty"`
	Revision        int64  `json:"revision,omitempty"`
	Adapter         string `json:"adapter,omitempty"`
	ConfiguredModel string `json:"configured_model,omitempty"`
	ResolvedModel   string `json:"resolved_model,omitempty"`
}

// SystemOneEvaluateInputFingerprint projects content-free input sizes and hash.
type SystemOneEvaluateInputFingerprint struct {
	Fields []systemone.FieldFingerprint `json:"fields,omitempty"`
	SHA256 string                       `json:"sha256,omitempty"`
}

// hashSubmittedSystemOneRule computes the sha256 digest of the rule JSON bytes
// as submitted by the caller (trimming only outer whitespace, with no JSON
// canonicalisation, before resolved-instance injection; design §4.3, §5 condition 3).
func hashSubmittedSystemOneRule(rawRule []byte) string {
	sum := sha256.Sum256(bytes.TrimSpace(rawRule))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// buildSystemOneEvaluateRuleRef constructs the production RuleRef for
// standalone System One evaluation (seam condition 3):
//   - Consumer is always "system_one_evaluate".
//   - RuleID is always "" (no stored rule; never used as a cache/group/metric key).
//   - ContentHash is the sha256 hash of the rule as submitted.
func buildSystemOneEvaluateRuleRef(rawRule []byte) systemone.RuleRef {
	return systemone.RuleRef{
		Dialect:     systemone.DialectName,
		Consumer:    systemone.EvaluateConsumerName,
		RuleID:      "",
		ContentHash: hashSubmittedSystemOneRule(rawRule),
	}
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing data after JSON object")
	}
	return nil
}

// decodeCanonicalJSONObject decodes raw as a JSON object while rejecting any
// non-ASCII key, non-canonical-case key (any uppercase character), or
// duplicate key (exact or case-insensitive). This closes case-variant and
// Unicode case-folding key smuggling (e.g. U+017F long s) across Go's
// case-insensitive struct decoder (security audit Delta 3 M1, Delta 4 I5).
func decodeCanonicalJSONObject(raw []byte, level string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode %s object: %w", level, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, fmt.Errorf("%s must be a JSON object", level)
	}
	out := make(map[string]json.RawMessage)
	seenLower := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("decode %s key: %w", level, err)
		}
		k, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("%s key must be a string", level)
		}
		for i := 0; i < len(k); i++ {
			if k[i] >= 0x80 {
				return nil, fmt.Errorf("%s contains non-ASCII key %q", level, k)
			}
		}
		lower := strings.ToLower(k)
		if k != lower {
			return nil, fmt.Errorf("%s contains non-canonical key %q", level, k)
		}
		if _, dup := seenLower[lower]; dup {
			return nil, fmt.Errorf("%s contains duplicate key %q", level, k)
		}
		seenLower[lower] = struct{}{}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, fmt.Errorf("decode %s.%s: %w", level, k, err)
		}
		out[k] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode %s closing delimiter: %w", level, err)
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, fmt.Errorf("%s missing closing brace", level)
	}
	return out, nil
}

// patchSystemOneRuleBindingInstance validates canonical-case, non-duplicate
// keys on the envelope, spec, and binding objects and patches only
// spec.binding.instance on the raw-JSON view so empty-vs-absent fields
// (required: [], inputs, payload_paths, params) survive intact into
// spec.Compile without allowing case-variant key smuggling (review2 O1,
// security audit Delta 3 M1).
func patchSystemOneRuleBindingInstance(rawRule []byte, resolvedInstance string) ([]byte, error) {
	envMap, err := decodeCanonicalJSONObject(rawRule, "rule")
	if err != nil {
		return nil, err
	}
	rawSpec, ok := envMap["spec"]
	if !ok {
		return nil, errors.New("rule envelope missing spec object")
	}
	specMap, err := decodeCanonicalJSONObject(rawSpec, "rule.spec")
	if err != nil {
		return nil, err
	}

	var bindingMap map[string]json.RawMessage
	if rawBinding, hasBinding := specMap["binding"]; hasBinding {
		trimmed := bytes.TrimSpace(rawBinding)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			bindingMap, err = decodeCanonicalJSONObject(rawBinding, "rule.spec.binding")
			if err != nil {
				return nil, err
			}
		}
	}
	if bindingMap == nil {
		bindingMap = make(map[string]json.RawMessage, 1)
	}

	instJSON, err := json.Marshal(resolvedInstance)
	if err != nil {
		return nil, fmt.Errorf("encode resolved instance: %w", err)
	}
	bindingMap["instance"] = instJSON

	patchedBinding, err := json.Marshal(bindingMap)
	if err != nil {
		return nil, fmt.Errorf("encode spec binding object: %w", err)
	}
	specMap["binding"] = patchedBinding

	patchedSpec, err := json.Marshal(specMap)
	if err != nil {
		return nil, fmt.Errorf("encode rule spec object: %w", err)
	}
	envMap["spec"] = patchedSpec

	return json.Marshal(envMap)
}

func verifyCompiledSpecBinding(cs *spec.Compiled, resolvedInstance string) error {
	if cs == nil {
		return errors.New("compiled rule missing System One spec")
	}
	if cs.Spec.Binding.Instance != resolvedInstance || cs.Spec.Binding.Pool != "" {
		return fmt.Errorf("compiled rule binding (%q, pool=%q) does not match resolved instance %q",
			cs.Spec.Binding.Instance, cs.Spec.Binding.Pool, resolvedInstance)
	}
	return nil
}

// verifyCompiledSystemOneBinding enforces defence in depth after spec.Compile:
// the compiled rule MUST target exactly resolvedInstance with an empty pool
// binding, regardless of how the submitted JSON was encoded (security audit
// Delta 3 M1).
func verifyCompiledSystemOneBinding(compiled ruleengine.Compiled, resolvedInstance string) error {
	cs, ok := systemone.CompiledSpec(compiled)
	if !ok {
		return errors.New("compiled rule missing System One spec")
	}
	return verifyCompiledSpecBinding(cs, resolvedInstance)
}

func resolveEvaluateKind(reqKind string, sp *spec.Spec) (spec.Kind, error) {
	reqKind = strings.TrimSpace(reqKind)
	if reqKind != "" {
		k := spec.Kind(reqKind)
		switch k {
		case spec.KindFilter, spec.KindRoute, spec.KindJudgmentBool, spec.KindJudgmentChoice, spec.KindJudgments:
			return k, nil
		default:
			return "", fmt.Errorf("unsupported kind %q; must be one of filter, route, judgment_bool, judgment_choice, judgments", reqKind)
		}
	}
	if sp == nil || sp.Output == nil {
		return spec.KindJudgments, nil
	}
	q, ok := sp.QuestionByID(sp.Output.Question)
	if !ok {
		// Let spec.Compile produce the structured CompileError for spec.output.question.
		return spec.KindFilter, nil
	}
	switch q.Type {
	case spec.PrimitiveBinary:
		return spec.KindJudgmentBool, nil
	case spec.PrimitiveChoice:
		if len(sp.Output.Match) > 0 {
			return spec.KindFilter, nil
		}
		return spec.KindJudgmentChoice, nil
	default:
		return spec.KindJudgments, nil
	}
}

// clampEvaluateTimeout clamps a caller-supplied timeout_ms against maxEvalTime
// before converting milliseconds to time.Duration so huge values cannot
// overflow time.Duration into a negative timeout.
func clampEvaluateTimeout(timeoutMS int, maxEvalTime time.Duration) time.Duration {
	if timeoutMS <= 0 {
		return maxEvalTime
	}
	maxMS := maxEvalTime.Milliseconds()
	if maxMS <= 0 || int64(timeoutMS) >= maxMS {
		return maxEvalTime
	}
	return time.Duration(timeoutMS) * time.Millisecond
}

func systemOneEvaluateCallerKind(ctx context.Context, identity Identity) string {
	if GetAgentIdentityFromContext(ctx) != nil || identity.Type() == "agent" {
		return "agent"
	}
	if identity.Type() == "user" {
		return "user"
	}
	return identity.Type()
}

func systemOneEvaluateModeAllowsCaller(mode, callerKind string) bool {
	switch mode {
	case SystemOneEvaluationModeUsers:
		return callerKind == "user"
	case SystemOneEvaluationModeUsersAndAgents:
		return callerKind == "user" || callerKind == "agent"
	default:
		return false
	}
}

func systemOneEvaluationNotEnabledMessage(callerKind, mode string) string {
	return fmt.Sprintf(
		"standalone System One evaluation is not enabled for %s callers in this project (project setting systemOneEvaluation is %s)",
		callerKind, mode,
	)
}

// handleProjectSystemOneEvaluate handles POST
// /api/v1/projects/{projectId}/system-one/evaluations (ptone/scion#10138,
// design §4.1 steps 1–7).
func (s *Server) handleProjectSystemOneEvaluate(w http.ResponseWriter, r *http.Request, projectID string) {
	ctx := r.Context()

	// Step 1: Experiment gate (404 when either hub.system_one or hub.system_one_evaluate is off).
	if !s.experimentEnabled(experiments.SystemOne) || !s.experimentEnabled(experiments.SystemOneEvaluate) {
		s.recordSystemOneEvaluateRefusal(ctx, sanitizeUnresolvedSystemOneProjectID(projectID), ErrCodeExperimentDisabled)
		NotFound(w, "Endpoint")
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	// Step 2: Authentication, project resolution, cross-project agent isolation, and authz.
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		s.recordSystemOneEvaluateRefusal(ctx, sanitizeUnresolvedSystemOneProjectID(projectID), ErrCodeUnauthorized)
		Unauthorized(w)
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			s.recordSystemOneEvaluateRefusal(ctx, sanitizeUnresolvedSystemOneProjectID(projectID), ErrCodeNotFound)
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Project isolation runs before authorization so a cross-project agent
	// caller gets 404 and is not told the project exists (design §4.6).
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if project.ID != agentIdent.ProjectID() {
			s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeNotFound)
			NotFound(w, "Project")
			return
		}
	}

	if !s.authorize(w, r, projectResource(project), ActionEvaluate) {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeForbidden)
		return
	}

	// Step 3: Project opt-in via EffectiveSystemOneEvaluationConfig and caller kind vs mode.
	cfg, err := s.EffectiveSystemOneEvaluationConfig(ctx, project)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	callerKind := systemOneEvaluateCallerKind(ctx, identity)
	if !systemOneEvaluateModeAllowsCaller(cfg.Mode, callerKind) {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeEvaluationNotEnabled)
		writeError(w, http.StatusForbidden, ErrCodeEvaluationNotEnabled,
			systemOneEvaluationNotEnabledMessage(callerKind, cfg.Mode), nil)
		return
	}

	// Step 4: Decode, size bounds, instance resolution, and spec compile against evaluate@v1.
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxSystemOneEvaluateBodyBytes+1))
	if err != nil {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeValidationError)
		writeError(w, http.StatusBadRequest, ErrCodeValidationError, "failed to read request body", nil)
		return
	}
	if len(body) > MaxSystemOneEvaluateBodyBytes {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInputTooLarge)
		writeError(w, http.StatusBadRequest, ErrCodeInputTooLarge,
			fmt.Sprintf("request body exceeds maximum size of %d bytes", MaxSystemOneEvaluateBodyBytes), nil)
		return
	}

	var req SystemOneEvaluateRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeValidationError)
		writeError(w, http.StatusBadRequest, ErrCodeValidationError,
			fmt.Sprintf("invalid request payload: %v", err), nil)
		return
	}

	if req.V != SystemOneEvaluateVersion {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeUnsupportedVersion)
		writeError(w, http.StatusBadRequest, ErrCodeUnsupportedVersion,
			fmt.Sprintf("unsupported evaluation API version %d; expected %d", req.V, SystemOneEvaluateVersion), nil)
		return
	}

	if req.TimeoutMS < 0 {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeValidationError)
		writeError(w, http.StatusBadRequest, ErrCodeValidationError, "timeout_ms must be non-negative", nil)
		return
	}

	rawRule := bytes.TrimSpace(req.Rule)
	if len(rawRule) == 0 || bytes.Equal(rawRule, []byte("null")) {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule, "rule is required", nil)
		return
	}
	if len(rawRule) > MaxSystemOneEvaluateRuleBytes {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule,
			fmt.Sprintf("rule length %d exceeds maximum %d bytes", len(rawRule), MaxSystemOneEvaluateRuleBytes), nil)
		return
	}

	// Build the production RuleRef from the rule as submitted before injecting
	// the resolved instance into the compiled binding (design §4.3, §5 seam 3).
	ruleRef := buildSystemOneEvaluateRuleRef(rawRule)

	// Reject non-canonical-case or duplicate keys at envelope/spec/binding
	// levels before struct decoding and instance resolution (Delta 3 M1).
	if envMap, err := decodeCanonicalJSONObject(rawRule, "rule"); err != nil {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule, err.Error(), nil)
		return
	} else if rawSpec, ok := envMap["spec"]; ok {
		specMap, err := decodeCanonicalJSONObject(rawSpec, "rule.spec")
		if err != nil {
			s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRule, err.Error(), nil)
			return
		}
		if rawBinding, hasBinding := specMap["binding"]; hasBinding {
			trimmed := bytes.TrimSpace(rawBinding)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
				if _, err := decodeCanonicalJSONObject(rawBinding, "rule.spec.binding"); err != nil {
					s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
					writeError(w, http.StatusBadRequest, ErrCodeInvalidRule, err.Error(), nil)
					return
				}
			}
		}
	}

	var env spec.Envelope
	if err := decodeStrictJSON(rawRule, &env); err != nil {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule,
			fmt.Sprintf("invalid rule envelope: %v", err), nil)
		return
	}
	if env.Dialect != "" && env.Dialect != systemone.DialectName {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeUnsupportedDialect)
		writeError(w, http.StatusBadRequest, ErrCodeUnsupportedDialect,
			fmt.Sprintf("unsupported rule dialect %q; expected %q", env.Dialect, systemone.DialectName), nil)
		return
	}
	if strings.TrimSpace(env.Spec.Binding.Pool) != "" {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule,
			"pool binding is not supported for standalone evaluation", nil)
		return
	}

	resolvedKind, err := resolveEvaluateKind(req.Kind, &env.Spec)
	if err != nil {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeValidationError)
		writeError(w, http.StatusBadRequest, ErrCodeValidationError, err.Error(), nil)
		return
	}

	// Build and validate untrusted evaluate@v1 input fields.
	var (
		inputFields []systemoneprovider.InputField
		totalBytes  int
	)
	if req.Input != nil {
		if req.Input.Text != nil {
			textLen := len(*req.Input.Text)
			if env.OnOversize != spec.OversizeTruncate && textLen > spec.EvaluateFieldMaxBytes {
				s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInputTooLarge)
				writeError(w, http.StatusBadRequest, ErrCodeInputTooLarge,
					fmt.Sprintf("input.text length %d exceeds maximum %d bytes", textLen, spec.EvaluateFieldMaxBytes), nil)
				return
			}
			totalBytes += textLen
			inputFields = append(inputFields, systemoneprovider.InputField{
				Name:  spec.EvaluateFieldText,
				Kind:  spec.FieldKindText,
				Value: *req.Input.Text,
				Trust: spec.TrustUntrusted,
			})
		}
		trimmedJSON := bytes.TrimSpace(req.Input.JSON)
		if len(trimmedJSON) > 0 && !bytes.Equal(trimmedJSON, []byte("null")) {
			jsonLen := len(trimmedJSON)
			if jsonLen > spec.EvaluateFieldMaxBytes {
				s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInputTooLarge)
				writeError(w, http.StatusBadRequest, ErrCodeInputTooLarge,
					fmt.Sprintf("input.json length %d exceeds maximum %d bytes", jsonLen, spec.EvaluateFieldMaxBytes), nil)
				return
			}
			totalBytes += jsonLen
			inputFields = append(inputFields, systemoneprovider.InputField{
				Name:  spec.EvaluateFieldJSON,
				Kind:  spec.FieldKindJSON,
				Value: string(trimmedJSON),
				Trust: spec.TrustUntrusted,
			})
		}
		if env.OnOversize != spec.OversizeTruncate && totalBytes > spec.EvaluateMaxTotalBytes {
			s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInputTooLarge)
			writeError(w, http.StatusBadRequest, ErrCodeInputTooLarge,
				fmt.Sprintf("total input size %d exceeds maximum %d bytes", totalBytes, spec.EvaluateMaxTotalBytes), nil)
			return
		}
	}

	// Instance resolution (§4.3): request instance -> spec binding.instance -> project default.
	resolvedInstance := strings.TrimSpace(req.Instance)
	if resolvedInstance == "" {
		resolvedInstance = strings.TrimSpace(env.Spec.Binding.Instance)
	}
	if resolvedInstance == "" {
		resolvedInstance = cfg.DefaultInstance
	}
	if resolvedInstance == "" {
		// Distinguish a configured default that fell out of the effective subset
		// (§4.6) from no resolvable instance at all (§4.3).
		if project.Annotations != nil &&
			strings.TrimSpace(project.Annotations[projectSettingSystemOneEvaluationDefaultInstance]) != "" {
			s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInstanceNotEnabledForEvaluation)
			writeError(w, http.StatusBadRequest, ErrCodeInstanceNotEnabledForEvaluation,
				"project default System One evaluation instance is no longer enabled for standalone evaluation", nil)
			return
		}
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInstanceRequired)
		writeError(w, http.StatusBadRequest, ErrCodeInstanceRequired,
			"no System One instance specified and no project evaluation default is configured", nil)
		return
	}

	if !slices.Contains(cfg.Instances, resolvedInstance) {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInstanceNotEnabledForEvaluation)
		writeError(w, http.StatusBadRequest, ErrCodeInstanceNotEnabledForEvaluation,
			fmt.Sprintf("System One instance %q is not enabled for standalone evaluation in this project", resolvedInstance), nil)
		return
	}

	// Enforcement (2) (§4.6): re-check the live instance record in the handler
	// before compile, limits, or any secret read / provider call.
	instRecord, err := s.store.GetSystemOneInstanceByName(ctx, resolvedInstance)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInstanceNotEnabledForEvaluation)
			writeError(w, http.StatusBadRequest, ErrCodeInstanceNotEnabledForEvaluation,
				fmt.Sprintf("System One instance %q is not enabled for standalone evaluation", resolvedInstance), nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if !instRecord.Enabled || !systemoneprovider.IsHubScopedCredentialOptions(instRecord.Options) {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInstanceNotEnabledForEvaluation)
		writeError(w, http.StatusBadRequest, ErrCodeInstanceNotEnabledForEvaluation,
			fmt.Sprintf("System One instance %q is not eligible for standalone evaluation", resolvedInstance), nil)
		return
	}

	// Patch only spec.binding.instance on a raw-JSON view of rawRule so
	// empty-vs-absent slices (required, inputs, payload_paths, params) survive
	// into spec.Compile while the runtime evaluates resolvedInstance (design §4.3).
	compiledRuleJSON, err := patchSystemOneRuleBindingInstance(rawRule, resolvedInstance)
	if err != nil {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule, "failed to encode compiled rule", nil)
		return
	}

	compileCtx := systemone.WithHubScopedCredentialsOnly(systemone.WithProjectID(ctx, project.ID))
	compiled, err := s.rules.Compile(
		compileCtx,
		systemone.DialectName,
		string(compiledRuleJSON),
		ruleengine.Kind(resolvedKind),
		ruleengine.EnvironmentRef{
			Name:         spec.EvaluateEnvironmentName,
			Consumer:     systemone.EvaluateConsumerName,
			MaxRuleBytes: MaxSystemOneEvaluateRuleBytes,
		},
	)
	if err != nil {
		var unsup *ruleengine.UnsupportedDialectError
		if errors.As(err, &unsup) {
			s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeUnsupportedDialect)
			writeError(w, http.StatusBadRequest, ErrCodeUnsupportedDialect, unsup.Error(), nil)
			return
		}
		var ce *spec.CompileError
		if errors.As(err, &ce) {
			s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
			details := map[string]interface{}{
				"category": string(ce.Category),
			}
			if ce.Path != "" {
				details["path"] = ce.Path
			}
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRule, ce.Error(), details)
			return
		}
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule, err.Error(), nil)
		return
	}

	if err := verifyCompiledSystemOneBinding(compiled, resolvedInstance); err != nil {
		s.recordSystemOneEvaluateRefusal(ctx, project.ID, ErrCodeInvalidRule)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRule, "rule binding does not match the resolved instance", nil)
		return
	}

	// Step 5: Rate and concurrency limits (after validation, before runtime).
	release, ok := s.acquireSystemOneEvaluateLimits(w, r, project.ID)
	if !ok {
		return
	}
	defer release()

	// Step 6: Execute via ruleengine.Engine.Evaluate with bounded timeout,
	// WithProjectID, and WithHubScopedCredentialsOnly (enforcement (3)).
	maxEvalTime := resolveSystemOneMaxEvalTime(s.config)
	evalTimeout := clampEvaluateTimeout(req.TimeoutMS, maxEvalTime)

	spanCtx, span := tracer.Start(ctx, "hub.system_one.evaluate")
	defer span.End()

	span.SetAttributes(
		attribute.String("system_one.consumer", systemone.EvaluateConsumerName),
		attribute.String("system_one.rule_content_hash", ruleRef.ContentHash),
		attribute.String("system_one.caller_kind", callerKind),
		attribute.String("system_one.caller_id", identity.ID()),
		attribute.String("system_one.project_id", project.ID),
		attribute.String("system_one.instance", resolvedInstance),
	)

	evalCtx, cancel := context.WithTimeout(spanCtx, evalTimeout)
	defer cancel()
	evalCtx = systemone.WithHubScopedCredentialsOnly(systemone.WithProjectID(evalCtx, project.ID))

	dec, evalErr := s.rules.Evaluate(
		evalCtx,
		compiled,
		ruleengine.Input{
			Payload: systemone.Request{
				Input:     systemone.Input{Fields: inputFields},
				ProjectID: project.ID,
				RuleID:    "", // Seam 3: empty RuleID for standalone evaluation
			},
		},
		ruleengine.Budget{MaxEvalTime: evalTimeout},
	)

	var eval *systemone.Evaluation
	if detail, ok := dec.Detail.(*systemone.Evaluation); ok && detail != nil {
		eval = detail
	} else if extracted, ok := systemone.EvaluationFrom(evalErr); ok && extracted != nil {
		eval = extracted
	}
	if eval == nil {
		reason := string(systemoneprovider.FailInternal)
		if errors.Is(evalErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			reason = string(systemoneprovider.FailCanceled)
		} else if errors.Is(evalErr, context.DeadlineExceeded) {
			reason = string(systemoneprovider.FailTimeout)
		}
		eval = &systemone.Evaluation{
			Rule:      ruleRef,
			ProjectID: project.ID,
			Class:     systemone.ClassFailed,
			Reason:    reason,
		}
	} else {
		ruleRef.Native = eval.Rule.Native
		eval.Rule = ruleRef
	}

	span.SetAttributes(
		attribute.String("system_one.eval_id", eval.EvalID),
		attribute.String("system_one.class", string(eval.Class)),
		attribute.String("system_one.reason", eval.Reason),
	)

	// Step 7: Response v1 projection, content-free audit event, and metrics.
	resp := projectSystemOneEvaluateResponse(eval, dec, resolvedInstance, instRecord)

	cc := GetCredentialContextFromContext(ctx)
	LogSystemOneEvaluationEvent(ctx, s.GetAuditLogger(), &SystemOneEvaluationEvent{
		EvalID:           eval.EvalID,
		ProjectID:        project.ID,
		Consumer:         systemone.EvaluateConsumerName,
		CallerKind:       callerKind,
		CallerID:         identity.ID(),
		CredentialKind:   string(cc.Kind),
		CredentialID:     cc.ID,
		InstanceName:     resp.Instance.Name,
		InstanceRevision: resp.Instance.Revision,
		Adapter:          resp.Instance.Adapter,
		ConfiguredModel:  resp.Instance.ConfiguredModel,
		ResolvedModel:    resp.Instance.ResolvedModel,
		Rule:             ruleRef,
		Input:            eval.Input,
		Class:            string(eval.Class),
		Reason:           eval.Reason,
		Usage:            eval.Usage,
		ElapsedMS:        resp.Timing.ElapsedMS,
		Auth:             eval.Auth,
		RequestID:        logging.RequestIDFromContext(ctx),
		Timestamp:        time.Now().UTC(),
	})

	s.recordSystemOneEvaluateOutcome(ctx, eval.Class, eval.Elapsed, eval.Usage)

	writeJSON(w, http.StatusOK, resp)
}

func projectSystemOneEvaluateResponse(
	eval *systemone.Evaluation,
	dec ruleengine.Decision,
	resolvedInstance string,
	instRecord *store.SystemOneInstance,
) SystemOneEvaluateResponse {
	resp := SystemOneEvaluateResponse{
		V:      SystemOneEvaluateVersion,
		EvalID: eval.EvalID,
		Class:  string(eval.Class),
		Reason: eval.Reason,
		Usage:  eval.Usage,
		Timing: SystemOneEvaluateTiming{
			ElapsedMS: max(eval.Elapsed.Milliseconds(), int64(0)),
		},
		Instance: SystemOneEvaluateInstance{
			Name:            resolvedInstance,
			ConfiguredModel: eval.ConfiguredModel,
			ResolvedModel:   eval.ResolvedModel,
		},
		Notes: slices.Clone(eval.Notes),
		Input: SystemOneEvaluateInputFingerprint{
			Fields: slices.Clone(eval.Input.Fields),
			SHA256: eval.Input.SHA256,
		},
	}

	if instRecord != nil {
		if resp.Instance.Adapter == "" {
			resp.Instance.Adapter = instRecord.Adapter
		}
		if resp.Instance.Revision == 0 {
			resp.Instance.Revision = instRecord.Revision
		}
		if resp.Instance.ConfiguredModel == "" {
			resp.Instance.ConfiguredModel = instRecord.Model
		}
	}

	if len(eval.Attempts) > 0 {
		attempts := make([]SystemOneEvaluateAttempt, len(eval.Attempts))
		for i, a := range eval.Attempts {
			attempts[i] = SystemOneEvaluateAttempt{
				DurationMS: max(a.Duration.Milliseconds(), int64(0)),
				Outcome:    a.Outcome,
				Reason:     a.Reason,
				Retries:    a.Retries,
			}
		}
		resp.Timing.Attempts = attempts
		last := eval.Attempts[len(eval.Attempts)-1]
		if last.Instance != "" {
			resp.Instance.Name = last.Instance
		}
		if last.InstanceRevision > 0 {
			resp.Instance.Revision = last.InstanceRevision
		}
		if last.Adapter != "" {
			resp.Instance.Adapter = last.Adapter
		}
		if last.ConfiguredModel != "" && resp.Instance.ConfiguredModel == "" {
			resp.Instance.ConfiguredModel = last.ConfiguredModel
		}
	}

	if eval.Class == systemone.ClassSuccess {
		out := &SystemOneEvaluateOutcome{
			Kind: string(dec.Kind),
		}
		switch spec.Kind(dec.Kind) {
		case spec.KindFilter, spec.KindJudgmentBool:
			b := dec.Bool
			out.Bool = &b
		case spec.KindRoute, spec.KindJudgmentChoice:
			out.String = dec.String
		}
		resp.Outcome = out
	}

	if len(eval.Answers) > 0 {
		answers := make(map[string]SystemOneEvaluateAnswer, len(eval.Answers))
		for qid, a := range eval.Answers {
			answers[qid] = SystemOneEvaluateAnswer{
				Primitive:     a.Primitive,
				Status:        a.Status,
				Required:      a.Required,
				Bool:          a.Bool,
				Choice:        a.Choice,
				Level:         a.Level,
				Distribution:  a.Distribution,
				Metrics:       a.Metrics,
				NativeMetrics: a.NativeMetrics,
				Abstained:     a.Abstained,
				Tied:          a.Tied,
			}
		}
		resp.Answers = answers
	}

	if len(eval.Uncertainty) > 0 {
		unc := make([]SystemOneEvaluateThresholdCheck, len(eval.Uncertainty))
		for i, u := range eval.Uncertainty {
			unc[i] = SystemOneEvaluateThresholdCheck{
				Question:  u.Question,
				Metric:    u.Metric,
				Unit:      u.Unit,
				Direction: u.Direction,
				Threshold: u.Threshold,
				Observed:  u.Observed,
				Crossed:   u.Crossed,
			}
		}
		resp.Uncertainty = unc
	}

	return resp
}

// SystemOneEvaluationRefusalEvent is the typed, content-free structured log
// record emitted when an authenticated caller's standalone System One
// evaluation request is refused (ptone/scion#10287, design §§4.8, 4.10).
//
// Security invariants:
//   - Never carries rule text, instructions, input text/JSON, secret names,
//     credential fields, or provider endpoints.
//   - RefusalCode is normalized to a closed refusal code.
//   - Emission is bounded per caller by Server.systemOneEvalRefusalLogLimiter.
type SystemOneEvaluationRefusalEvent struct {
	ProjectID   string    `json:"project_id"`
	CallerKind  string    `json:"caller_kind"`
	CallerID    string    `json:"caller_id"`
	RefusalCode string    `json:"refusal"`
	RequestID   string    `json:"request_id,omitempty"`
	Timestamp   time.Time `json:"timestamp"`
}

// systemOneEvaluationRefusalAuditor is implemented by audit loggers that record
// standalone System One evaluation refusals (LogAuditLogger does). It is
// separate from AuditLogger so unrelated mock loggers need no change.
type systemOneEvaluationRefusalAuditor interface {
	LogSystemOneEvaluationRefusalEvent(ctx context.Context, event *SystemOneEvaluationRefusalEvent) error
}

// LogSystemOneEvaluationRefusalEvent logs one content-free structured line for
// an authenticated standalone System One evaluation refusal.
func (l *LogAuditLogger) LogSystemOneEvaluationRefusalEvent(ctx context.Context, event *SystemOneEvaluationRefusalEvent) error {
	if l == nil || event == nil {
		return nil
	}
	ts := event.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	attrs := []slog.Attr{
		slog.String("event_type", "system_one_evaluation_refusal"),
		slog.String("audit_action", "system_one.evaluate"),
		slog.String("refusal", closedSystemOneEvaluateRefusalCode(event.RefusalCode)),
		slog.String("caller_kind", event.CallerKind),
		slog.String("caller_id", event.CallerID),
		slog.String("project_id", event.ProjectID),
		slog.String("timestamp", ts.UTC().Format(time.RFC3339)),
	}
	if event.RequestID != "" {
		attrs = append(attrs, slog.String("request_id", event.RequestID))
	}

	l.logger().LogAttrs(ctx, slog.LevelInfo, "system_one evaluation refused", attrs...)
	return nil
}

// LogSystemOneEvaluationRefusalEvent emits event through logger when logger
// supports standalone System One evaluation refusal attribution.
func LogSystemOneEvaluationRefusalEvent(ctx context.Context, logger AuditLogger, event *SystemOneEvaluationRefusalEvent) {
	if logger == nil || event == nil {
		return
	}
	if a, ok := logger.(systemOneEvaluationRefusalAuditor); ok {
		_ = a.LogSystemOneEvaluationRefusalEvent(ctx, event)
	}
}

// sanitizeUnresolvedSystemOneProjectID bounds a caller-supplied URL project
// segment on pre-resolution refusals (experiment_disabled, project not_found)
// so arbitrary or oversized caller text never enters the structured audit log:
// canonical UUID-shaped segments are preserved; any other value is replaced
// with its byte length ("unresolved:len=<n>").
func sanitizeUnresolvedSystemOneProjectID(raw string) string {
	if len(raw) == 36 {
		if u, err := uuid.Parse(raw); err == nil {
			return u.String()
		}
	}
	return "unresolved:len=" + strconv.Itoa(len(raw))
}

func closedSystemOneEvaluateRefusalCode(code string) string {
	switch code {
	case ErrCodeExperimentDisabled,
		ErrCodeNotFound,
		ErrCodeForbidden,
		ErrCodeEvaluationNotEnabled,
		ErrCodeValidationError,
		ErrCodeInputTooLarge,
		ErrCodeUnsupportedVersion,
		ErrCodeInvalidRule,
		ErrCodeUnsupportedDialect,
		ErrCodeInstanceRequired,
		ErrCodeInstanceNotEnabledForEvaluation,
		ErrCodeRateLimited,
		"canceled":
		return code
	default:
		return "unknown"
	}
}

func (s *Server) logSystemOneEvaluateRefusal(ctx context.Context, projectID, refusalCode string) {
	// Unauthenticated 401 refusals stay as they are (ptone/scion#10287).
	if refusalCode == ErrCodeUnauthorized {
		return
	}
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return
	}

	callerKind := systemOneEvaluateCallerKind(ctx, identity)
	callerID := identity.ID()
	if s.systemOneEvalRefusalLogLimiter != nil {
		if allowed, _ := s.systemOneEvalRefusalLogLimiter.Allow(callerKind + ":" + callerID); !allowed {
			return
		}
	}

	LogSystemOneEvaluationRefusalEvent(ctx, s.GetAuditLogger(), &SystemOneEvaluationRefusalEvent{
		ProjectID:   projectID,
		CallerKind:  callerKind,
		CallerID:    callerID,
		RefusalCode: closedSystemOneEvaluateRefusalCode(refusalCode),
		RequestID:   logging.RequestIDFromContext(ctx),
		Timestamp:   time.Now().UTC(),
	})
}
