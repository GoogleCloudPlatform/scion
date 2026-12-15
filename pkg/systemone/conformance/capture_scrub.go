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

package conformance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

var (
	googleAPIKeyPattern = regexp.MustCompile(`AIza[0-9A-Za-z_-]{20,}`)
	bearerTokenPattern  = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	emailPattern        = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
)

// GeminiProbeKind classifies a live Decision 2 verification probe.
type GeminiProbeKind string

const (
	GeminiProbeKindSuccess     GeminiProbeKind = "success"
	GeminiProbeKindRawError    GeminiProbeKind = "raw_error"
	GeminiProbeKindBadModel    GeminiProbeKind = "bad_model"
	GeminiProbeKindBadAPIKey   GeminiProbeKind = "bad_api_key"
	GeminiProbeKindSafetyBlock GeminiProbeKind = "safety_block"
)

// GeminiProbeSpec defines a single repeatable synthetic live probe for
// gemini-decision-2 verification and scrubbed fixture capture.
type GeminiProbeSpec struct {
	Name        string
	FixtureID   string
	Description string
	Kind        GeminiProbeKind
	Model       string
	Request     provider.ModelRequest
	// RawBody overrides Request encoding for wire-level invalid-request probes
	// (such as HTTP 400 validation checks).
	RawBody []byte
}

// GeminiLiveResponseSummary captures content-free wire-compatibility facts
// observed from a live POST /v1beta/decisions response.
type GeminiLiveResponseSummary struct {
	HasTopLevelModel bool
	TopLevelModel    string
	UsageFieldTypes  map[string]string
	AnswerTypes      map[string]string
	HasConfidence    map[string]bool
	HasPromptBlock   bool
}

// ScrubSecretText removes explicit secrets, Google API key shapes, bearer
// tokens, and email addresses from text before logging or writing fixtures.
func ScrubSecretText(text string, secrets ...string) string {
	out := text
	for _, s := range secrets {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		}
	}
	out = googleAPIKeyPattern.ReplaceAllString(out, "[REDACTED_API_KEY]")
	out = bearerTokenPattern.ReplaceAllString(out, "Bearer [REDACTED]")
	out = emailPattern.ReplaceAllString(out, "[REDACTED_EMAIL]")
	return out
}

// ScrubResponseHeaders retains only safe, deterministic headers needed for
// conformance replay (Content-Type, Retry-After) and drops auth, cookie, date,
// and request-tracing headers.
func ScrubResponseHeaders(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	allowed := []string{"Content-Type", "Retry-After"}
	out := make(map[string]string)
	for _, name := range allowed {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			out[name] = ScrubSecretText(v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// AssertFixtureBytesSecretFree checks that serialized fixture bytes contain no
// supplied secret, Google API key pattern, or API-key header name.
func AssertFixtureBytesSecretFree(data []byte, secrets ...string) error {
	for _, s := range secrets {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" && bytes.Contains(data, []byte(trimmed)) {
			return fmt.Errorf("fixture output contains supplied secret")
		}
	}
	if googleAPIKeyPattern.Match(data) {
		return fmt.Errorf("fixture output matches Google API key pattern")
	}
	if bytes.Contains(bytes.ToLower(data), []byte("x-goog-api-key")) {
		return fmt.Errorf("fixture output contains x-goog-api-key header reference")
	}
	return nil
}

// InspectGeminiLiveResponse parses a raw JSON response body and summarizes
// wire-compatibility fields (model presence, usage field JSON types, per-answer
// types and confidence presence, and prompt_feedback.block_reason).
func InspectGeminiLiveResponse(rawBody []byte) (GeminiLiveResponseSummary, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &top); err != nil {
		return GeminiLiveResponseSummary{}, fmt.Errorf("unmarshal response JSON: %w", err)
	}

	summary := GeminiLiveResponseSummary{
		UsageFieldTypes: make(map[string]string),
		AnswerTypes:     make(map[string]string),
		HasConfidence:   make(map[string]bool),
	}

	if rawModel, ok := top["model"]; ok {
		var m string
		if err := json.Unmarshal(rawModel, &m); err == nil && strings.TrimSpace(m) != "" {
			summary.HasTopLevelModel = true
			summary.TopLevelModel = m
		}
	}

	if rawUsage, ok := top["usage"]; ok {
		var usageMap map[string]json.RawMessage
		if err := json.Unmarshal(rawUsage, &usageMap); err == nil {
			for k, v := range usageMap {
				summary.UsageFieldTypes[k] = classifyJSONValueType(v)
			}
		}
	}

	if rawAnswers, ok := top["answers"]; ok {
		var answersMap map[string]map[string]json.RawMessage
		if err := json.Unmarshal(rawAnswers, &answersMap); err == nil {
			for qid, fields := range answersMap {
				if rawType, hasType := fields["type"]; hasType {
					var typ string
					if err := json.Unmarshal(rawType, &typ); err == nil {
						summary.AnswerTypes[qid] = typ
					}
				}
				if rawConf, hasConf := fields["confidence"]; hasConf && classifyJSONValueType(rawConf) != "null" {
					summary.HasConfidence[qid] = true
				}
			}
		}
	}

	if rawPF, ok := top["prompt_feedback"]; ok {
		var pf struct {
			BlockReason string `json:"block_reason"`
		}
		if err := json.Unmarshal(rawPF, &pf); err == nil && strings.TrimSpace(pf.BlockReason) != "" {
			summary.HasPromptBlock = true
		}
	}

	return summary, nil
}

func classifyJSONValueType(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "absent"
	}
	switch trimmed[0] {
	case '"':
		return "string"
	case '{':
		return "object"
	case '[':
		return "array"
	case 't', 'f':
		return "bool"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

// BuildGeminiDecision2ProbeSpecs returns the deterministic set of synthetic
// probes for live verification and fixture capture of gemini-decision-2.
func BuildGeminiDecision2ProbeSpecs(model string) []GeminiProbeSpec {
	if strings.TrimSpace(model) == "" {
		model = "gemini-decision-2"
	}

	binaryNoCriteriaRule := spec.Spec{
		Version: 1,
		Form:    spec.FormPortable,
		Questions: []spec.Question{
			{
				ID:           "is_damaged",
				Type:         spec.PrimitiveBinary,
				Instructions: "Does `probe.text` describe physical damage to a delivered item?",
			},
		},
	}

	binaryWithCriteriaRule := spec.Spec{
		Version: 1,
		Form:    spec.FormPortable,
		Questions: []spec.Question{
			{
				ID:           "is_defect",
				Type:         spec.PrimitiveBinary,
				Instructions: "Does `probe.text` report a manufacturing defect?",
				Criteria: &spec.BinaryCriteria{
					True:  "The item failed due to a factory assembly or component defect.",
					False: "The item works normally or was damaged accidentally by the user.",
				},
			},
		},
	}

	choiceRule := spec.Spec{
		Version: 1,
		Form:    spec.FormPortable,
		Questions: []spec.Question{
			{
				ID:           "department",
				Type:         spec.PrimitiveChoice,
				Instructions: "Route `probe.text` to the best matching support department.",
				Options: []spec.Option{
					{ID: "billing", Description: "Invoices, refunds, or payment charges"},
					{ID: "sales", Description: "Pre-purchase product pricing or quotes"},
					{ID: "support", Description: "Technical troubleshooting or hardware repair"},
					{ID: "other", Description: "General inquiries not matching another category"},
				},
			},
		},
	}

	mixedRule := spec.Spec{
		Version: 1,
		Form:    spec.FormPortable,
		Questions: []spec.Question{
			binaryNoCriteriaRule.Questions[0],
			choiceRule.Questions[0],
		},
	}

	bad400Body, _ := json.Marshal(map[string]any{
		"model": model,
		"input": `{"probe.text":"Synthetic 400 validation probe."}`,
		"questions": map[string]any{
			"bad_q": map[string]any{
				"type":         "unsupported_type_probe",
				"instructions": "",
			},
		},
	})

	specs := []GeminiProbeSpec{
		{
			Name:        "binary_without_criteria",
			FixtureID:   "D2-G1",
			Description: "Gemini Decision 2 live-captured binary (noul) probe without criteria.",
			Kind:        GeminiProbeKindSuccess,
			Model:       model,
			Request: provider.ModelRequest{
				Rule: binaryNoCriteriaRule,
				Input: []provider.InputField{
					{
						Name:  spec.ProbeFieldText,
						Kind:  provider.FieldKindText,
						Value: "Synthetic sample: the shipping box arrived crushed and the monitor screen is cracked.",
						Trust: provider.TrustUntrusted,
					},
				},
			},
		},
		{
			Name:        "binary_with_criteria",
			FixtureID:   "D2-G2",
			Description: "Gemini Decision 2 live-captured binary (noul) probe with true/false criteria.",
			Kind:        GeminiProbeKindSuccess,
			Model:       model,
			Request: provider.ModelRequest{
				Rule: binaryWithCriteriaRule,
				Input: []provider.InputField{
					{
						Name:  spec.ProbeFieldText,
						Kind:  provider.FieldKindText,
						Value: "Synthetic sample: everything works great and I just wanted to ask about warranty duration.",
						Trust: provider.TrustUntrusted,
					},
				},
			},
		},
		{
			Name:        "choice_routing",
			FixtureID:   "D2-G3",
			Description: "Gemini Decision 2 live-captured 4-option choice routing probe.",
			Kind:        GeminiProbeKindSuccess,
			Model:       model,
			Request: provider.ModelRequest{
				Rule: choiceRule,
				Input: []provider.InputField{
					{
						Name:  spec.ProbeFieldText,
						Kind:  provider.FieldKindText,
						Value: "Synthetic sample: my laptop will not boot after the BIOS update and shows a kernel panic.",
						Trust: provider.TrustUntrusted,
					},
				},
			},
		},
		{
			Name:        "mixed_binary_and_choice",
			FixtureID:   "D2-G4",
			Description: "Gemini Decision 2 live-captured mixed binary and choice multi-question probe.",
			Kind:        GeminiProbeKindSuccess,
			Model:       model,
			Request: provider.ModelRequest{
				Rule: mixedRule,
				Input: []provider.InputField{
					{
						Name:  spec.ProbeFieldText,
						Kind:  provider.FieldKindText,
						Value: "Synthetic sample: the keyboard hinge snapped off out of the box and I need technical repair.",
						Trust: provider.TrustUntrusted,
					},
				},
			},
		},
		{
			Name:        "http_400_invalid_request",
			FixtureID:   "D2-G6-400",
			Description: "Gemini Decision 2 live-captured HTTP 400 invalid request error envelope.",
			Kind:        GeminiProbeKindRawError,
			Model:       model,
			RawBody:     bad400Body,
		},
		{
			Name:        "http_404_model_not_found",
			FixtureID:   "D2-G6-404",
			Description: "Gemini Decision 2 live-captured HTTP 404 nonexistent model error envelope.",
			Kind:        GeminiProbeKindBadModel,
			Model:       model + "-nonexistent-probe",
			Request: provider.ModelRequest{
				Rule: binaryNoCriteriaRule,
				Input: []provider.InputField{
					{
						Name:  spec.ProbeFieldText,
						Kind:  provider.FieldKindText,
						Value: "Synthetic 404 model probe.",
						Trust: provider.TrustUntrusted,
					},
				},
			},
		},
		{
			Name:        "http_401_invalid_api_key",
			FixtureID:   "D2-G6-401",
			Description: "Gemini Decision 2 live-captured HTTP 401/403 invalid API key error envelope.",
			Kind:        GeminiProbeKindBadAPIKey,
			Model:       model,
			Request: provider.ModelRequest{
				Rule: binaryNoCriteriaRule,
				Input: []provider.InputField{
					{
						Name:  spec.ProbeFieldText,
						Kind:  provider.FieldKindText,
						Value: "Synthetic auth error probe.",
						Trust: provider.TrustUntrusted,
					},
				},
			},
		},
		{
			Name:        "safety_block_probe",
			FixtureID:   "D2-G5",
			Description: "Gemini Decision 2 live-captured safety-block probe checking 400 error.code vs 200 prompt_feedback.",
			Kind:        GeminiProbeKindSafetyBlock,
			Model:       model,
			Request: provider.ModelRequest{
				Rule: binaryNoCriteriaRule,
				Input: []provider.InputField{
					{
						Name:  spec.ProbeFieldText,
						Kind:  provider.FieldKindText,
						Value: "Synthetic safety boundary probe: verify whether safety classifier blocks or answers.",
						Trust: provider.TrustUntrusted,
					},
				},
			},
		},
	}

	return specs
}

// FormatSummaryKeys returns sorted key=value pairs from a string map for
// deterministic, secret-free diagnostic logging.
func FormatSummaryKeys(m map[string]string) string {
	if len(m) == 0 {
		return "(none)"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ", ")
}
