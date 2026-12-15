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

package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/conformance"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/metrics"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/geminidecisions"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/jevwire"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubHeaderAdapter struct{}

func (stubHeaderAdapter) Name() string    { return "gemini_decisions" }
func (stubHeaderAdapter) Version() string { return "0.1.0-test" }

func (stubHeaderAdapter) Capabilities(inst provider.InstanceView) (provider.Capabilities, error) {
	if inst.Model == "" {
		return provider.Capabilities{}, provider.NewProviderError(provider.FailInvalidRequest, false, 0, 0, "model is required")
	}
	return provider.Capabilities{
		Primitives: map[string]provider.PrimitiveLimits{
			spec.PrimitiveBinary: {
				Supported:                true,
				DistributionCompleteness: provider.CompletenessComplete,
			},
			spec.PrimitiveChoice: {
				Supported:                true,
				MinOptions:               2,
				MaxOptions:               64,
				DistributionCompleteness: provider.CompletenessComplete,
			},
		},
		MaxQuestionsPerRequest: 64,
		MaxInputTokens:         262144,
		Truncation:             provider.TruncationNever,
		ReturnsDistribution:    true,
		NativeMetrics: []provider.MetricDecl{
			{
				Name:        "gemini.confidence",
				Unit:        metrics.UnitFraction,
				Min:         0,
				Max:         1,
				HigherMeans: "more_probable_top_outcome",
				Source:      metrics.SourceProviderDoc,
			},
		},
		Abstains:       false,
		SideEffectFree: true,
		AuthScheme: provider.AuthScheme{
			Kind:       provider.AuthKindHeader,
			HeaderName: "x-goog-api-key",
		},
	}, nil
}

func (a stubHeaderAdapter) Validate(inst provider.InstanceView, rule provider.RuleSpec) error {
	caps, err := a.Capabilities(inst)
	if err != nil {
		return err
	}
	cp := rule
	return spec.ValidatePortable(&cp, caps.SpecLimits())
}

func (stubHeaderAdapter) Invoke(ctx context.Context, tr provider.Transport, inst provider.InstanceView, req provider.ModelRequest) (provider.ModelResult, error) {
	inputMap := make(map[string]string, len(req.Input))
	for _, f := range req.Input {
		inputMap[f.Name] = f.Value
	}
	inputJSON, err := json.Marshal(inputMap)
	if err != nil {
		return provider.ModelResult{}, err
	}
	wirePayload, err := json.Marshal(struct {
		Model     string          `json:"model"`
		Input     string          `json:"input"`
		Questions []spec.Question `json:"questions"`
	}{
		Model:     inst.Model,
		Input:     string(inputJSON),
		Questions: req.Rule.Questions,
	})
	if err != nil {
		return provider.ModelResult{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, inst.Endpoint+"/v1beta/decisions", bytes.NewReader(wirePayload))
	if err != nil {
		return provider.ModelResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := tr.Do(httpReq)
	if err != nil {
		return provider.ModelResult{}, err
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return provider.ModelResult{HTTPStatus: resp.StatusCode},
			provider.NewProviderError(provider.FailAuth, false, 0, resp.StatusCode, "provider authentication rejected")
	}

	choice := "support"
	return provider.ModelResult{
		ResolvedModel: "",
		HTTPStatus:    resp.StatusCode,
		Usage:         provider.Usage{InputTokens: 48, OutputTokens: 0},
		Notes:         []string{provider.NoteModelUnreported},
		Answers: map[string]provider.Answer{
			"department": {
				QuestionID: "department",
				Primitive:  spec.PrimitiveChoice,
				Status:     provider.AnswerStatusAnswered,
				Choice:     &choice,
				Distribution: map[string]float64{
					"support": 0.99,
					"billing": 0.004,
					"sales":   0.003,
					"other":   0.002,
				},
				NativeMetrics: map[string]provider.Metric{
					"gemini.confidence": {
						Value:  0.99,
						Unit:   metrics.UnitFraction,
						Min:    0,
						Max:    1,
						Source: metrics.SourceProviderDoc,
					},
				},
				Notes: []string{provider.NoteOptionsSortedByProvider},
			},
		},
	}, nil
}

func TestHarness_SuiteConfigHeaderPlacementCapabilitiesAndIsolation(t *testing.T) {
	adapter := stubHeaderAdapter{}
	inst := provider.InstanceView{
		Name:     "gemini-conformance-stub",
		Revision: 1,
		Model:    "gemini-decision-1",
	}

	conformance.RunCapabilitiesCheck(t, adapter, inst, "gemini")

	cfg := conformance.SuiteConfig{
		Auth: egress.HeaderPlacement("x-goog-api-key"),
	}

	deptRule := spec.Spec{
		Version: 1,
		Form:    spec.FormPortable,
		Questions: []spec.Question{
			{
				ID:           "department",
				Type:         spec.PrimitiveChoice,
				Instructions: "Route `probe.text` to a department.",
				Options: []spec.Option{
					{ID: "billing", Description: "Billing questions"},
					{ID: "sales", Description: "Sales inquiries"},
					{ID: "support", Description: "Technical support"},
					{ID: "other", Description: "Anything else"},
				},
			},
		},
	}

	choice := "support"
	bundle := conformance.FixtureBundle{
		FixtureID:   "G0-HARNESS",
		Description: "Harness self-test for SuiteConfig.Auth header placement and 0.999 float-boundary choice example.",
		Adapter:     "gemini_decisions",
		Provenance: conformance.Provenance{
			Notice:  conformance.RequiredSyntheticNotice,
			Sources: []string{"https://ai.google.dev/gemini-api/docs/decisions-api"},
		},
		InvokeCases: []conformance.InvokeCase{
			{
				Name:         "header_auth_and_0999_choice_distribution",
				Model:        "gemini-decision-1",
				ExpectedPath: "/v1beta/decisions",
				Request: provider.ModelRequest{
					Rule: deptRule,
					Input: []provider.InputField{
						{Name: spec.ProbeFieldText, Kind: provider.FieldKindText, Value: "screen cracked", Trust: provider.TrustUntrusted},
					},
				},
				MockResponse: conformance.MockHTTPResponse{
					StatusCode: http.StatusOK,
					RawBody:    `{"answers":{}}`,
				},
				ExpectResult: &conformance.ExpectedResult{
					ResolvedModel: "",
					HTTPStatus:    http.StatusOK,
					Usage:         provider.Usage{InputTokens: 48, OutputTokens: 0},
					Notes:         []string{provider.NoteModelUnreported},
					Answers: map[string]conformance.ExpectedAnswer{
						"department": {
							Primitive: spec.PrimitiveChoice,
							Status:    provider.AnswerStatusAnswered,
							Choice:    &choice,
							Distribution: map[string]float64{
								"support": 0.99,
								"billing": 0.004,
								"sales":   0.003,
								"other":   0.002,
							},
							NativeMetrics: map[string]metrics.Metric{
								"gemini.confidence": {
									Value:  0.99,
									Unit:   metrics.UnitFraction,
									Min:    0,
									Max:    1,
									Source: metrics.SourceProviderDoc,
								},
							},
							Notes: []string{provider.NoteOptionsSortedByProvider},
						},
					},
				},
			},
			{
				Name:         "header_auth_401_error_never_leaks_canary",
				Model:        "gemini-decision-1",
				ExpectedPath: "/v1beta/decisions",
				Request: provider.ModelRequest{
					Rule: deptRule,
					Input: []provider.InputField{
						{Name: spec.ProbeFieldText, Kind: provider.FieldKindText, Value: "screen cracked", Trust: provider.TrustUntrusted},
					},
				},
				MockResponse: conformance.MockHTTPResponse{
					StatusCode: http.StatusUnauthorized,
					RawBody:    `{"error":{"code":401,"message":"CANARY_401_UNRESTRICTED_KEY"}}`,
				},
				ExpectError: &conformance.ExpectedError{
					Reason:          provider.FailAuth,
					Retryable:       false,
					HTTPStatus:      http.StatusUnauthorized,
					ErrorBodyCanary: "CANARY_401_UNRESTRICTED_KEY",
				},
			},
		},
	}

	conformance.RunBundle(t, adapter, bundle, cfg)

	conformance.RunUntrustedInputIsolationCheck(
		t,
		adapter,
		inst,
		deptRule,
		conformance.MockHTTPResponse{StatusCode: http.StatusOK, RawBody: `{}`},
		cfg,
		func(t testing.TB, rawReq []byte) string {
			t.Helper()
			var parsed struct {
				Model     string          `json:"model"`
				Questions json.RawMessage `json:"questions"`
			}
			require.NoError(t, json.Unmarshal(rawReq, &parsed))
			assert.Equal(t, "gemini-decision-1", parsed.Model)
			return parsed.Model + "\n" + string(parsed.Questions)
		},
	)
}

func TestHarness_ZeroSuiteConfigAuthDefaultsToBearer(t *testing.T) {
	adapter, ok := provider.Lookup(jevwire.AdapterNameTypeSafe)
	require.True(t, ok)

	bundle := conformance.LoadBundle(t, filepath.FromSlash("testdata/typesafe/f1_noul.json"))
	// Omitting SuiteConfig.Auth (zero Placement{}) continues to default to Bearer.
	conformance.RunBundle(t, adapter, bundle, conformance.SuiteConfig{})
}

type namedMetricStubAdapter struct {
	stubHeaderAdapter
	adapterName string
	metricName  string
}

func (a namedMetricStubAdapter) Name() string { return a.adapterName }

func (a namedMetricStubAdapter) Capabilities(inst provider.InstanceView) (provider.Capabilities, error) {
	caps, err := a.stubHeaderAdapter.Capabilities(inst)
	if err != nil {
		return provider.Capabilities{}, err
	}
	caps.NativeMetrics = []provider.MetricDecl{
		{
			Name:        a.metricName,
			Unit:        metrics.UnitFraction,
			Min:         0,
			Max:         1,
			HigherMeans: "more_probable_top_outcome",
			Source:      metrics.SourceProviderDoc,
		},
	}
	return caps, nil
}

type failureRecordingTB struct {
	testing.TB
	failed bool
}

func (r *failureRecordingTB) Helper()               {}
func (r *failureRecordingTB) Errorf(string, ...any) { r.failed = true }
func (r *failureRecordingTB) Error(...any)          { r.failed = true }
func (r *failureRecordingTB) Fail()                 { r.failed = true }

func TestHarness_CapabilitiesMetricNamespaceRequiresExplicitDeclaration(t *testing.T) {
	inst := provider.InstanceView{
		Name:     "ns-check",
		Revision: 1,
		Model:    "test-model",
	}

	// Exact adapter name match passes without extra namespaces.
	recExact := &failureRecordingTB{TB: t}
	conformance.RunCapabilitiesCheck(recExact, namedMetricStubAdapter{
		adapterName: "custom_adapter",
		metricName:  "custom_adapter.confidence",
	}, inst)
	assert.False(t, recExact.failed, "exact adapter name namespace must pass")

	// Prefix before '_' is NOT implicitly derived: gemini_foo with gemini.confidence must fail unless declared.
	recUndeclaredPrefix := &failureRecordingTB{TB: t}
	conformance.RunCapabilitiesCheck(recUndeclaredPrefix, namedMetricStubAdapter{
		adapterName: "gemini_foo",
		metricName:  "gemini.confidence",
	}, inst)
	assert.True(t, recUndeclaredPrefix.failed, "adapter prefix before '_' must not implicitly authorize namespace")

	// Explicitly declared namespace ("gemini" for "gemini_decisions") passes, while another namespace still fails.
	recDeclared := &failureRecordingTB{TB: t}
	conformance.RunCapabilitiesCheck(recDeclared, namedMetricStubAdapter{
		adapterName: "gemini_decisions",
		metricName:  "gemini.confidence",
	}, inst, "gemini")
	assert.False(t, recDeclared.failed, "explicitly declared namespace must pass")

	recWrongNS := &failureRecordingTB{TB: t}
	conformance.RunCapabilitiesCheck(recWrongNS, namedMetricStubAdapter{
		adapterName: "gemini_decisions",
		metricName:  "other.confidence",
	}, inst, "gemini")
	assert.True(t, recWrongNS.failed, "unlisted namespace must fail even when another namespace is declared")
}

func TestHarness_RecordedProvenanceAndLoadRecordedBundle(t *testing.T) {
	recSynth := &failureRecordingTB{TB: t}
	conformance.ValidateProvenance(recSynth, "synth", conformance.Provenance{
		Notice:  conformance.RequiredSyntheticNotice,
		Sources: []string{"https://ai.google.dev/api/decisions"},
	})
	assert.False(t, recSynth.failed, "synthetic provenance must pass ValidateProvenance")

	recSynthRejectRecorded := &failureRecordingTB{TB: t}
	conformance.ValidateProvenance(recSynthRejectRecorded, "recorded-as-synth", conformance.Provenance{
		Notice:  conformance.RequiredRecordedNotice,
		Sources: []string{"https://generativelanguage.googleapis.com/v1beta/decisions"},
	})
	assert.True(t, recSynthRejectRecorded.failed, "ValidateProvenance must reject recorded notice")

	recRecordedOK := &failureRecordingTB{TB: t}
	conformance.ValidateRecordedProvenance(recRecordedOK, "recorded", conformance.Provenance{
		Notice:  conformance.RequiredRecordedNotice,
		Sources: []string{"https://generativelanguage.googleapis.com/v1beta/decisions (model=gemini-decision-2)"},
	})
	assert.False(t, recRecordedOK.failed, "recorded provenance must pass ValidateRecordedProvenance")

	recRecordedRejectSynth := &failureRecordingTB{TB: t}
	conformance.ValidateRecordedProvenance(recRecordedRejectSynth, "synth-as-recorded", conformance.Provenance{
		Notice:  conformance.RequiredSyntheticNotice,
		Sources: []string{"https://ai.google.dev/api/decisions"},
	})
	assert.True(t, recRecordedRejectSynth.failed, "ValidateRecordedProvenance must reject synthetic notice")

	recAnyBoth := &failureRecordingTB{TB: t}
	conformance.ValidateAnyProvenance(recAnyBoth, "both", conformance.Provenance{
		Notice:  conformance.RequiredSyntheticNotice + "; " + conformance.RequiredRecordedNotice,
		Sources: []string{"https://ai.google.dev/api/decisions"},
	})
	assert.True(t, recAnyBoth.failed, "ValidateAnyProvenance must reject bundles carrying both notices")

	// Round-trip LoadRecordedBundle + RunBundle with a recorded-scrubbed Decision 2 bundle.
	tmpFile := filepath.Join(t.TempDir(), "d2_binary.json")
	boolTrue := true
	bundle := conformance.FixtureBundle{
		FixtureID:   "D2-G1",
		Description: "Offline self-test for recorded-scrubbed Decision 2 fixture execution.",
		Adapter:     geminidecisions.AdapterName,
		Provenance: conformance.Provenance{
			Notice:  conformance.RequiredRecordedNotice,
			Sources: []string{"https://generativelanguage.googleapis.com/v1beta/decisions (model=gemini-decision-2)"},
		},
		InvokeCases: []conformance.InvokeCase{
			{
				Name:         "binary_recorded_roundtrip",
				Model:        geminidecisions.KnownModelGeminiDecision2,
				ExpectedPath: geminidecisions.DecisionsPath,
				Request: provider.ModelRequest{
					Rule: spec.Spec{
						Version: 1,
						Form:    spec.FormPortable,
						Questions: []spec.Question{
							{
								ID:           "is_damaged",
								Type:         spec.PrimitiveBinary,
								Instructions: "Does `probe.text` describe physical damage?",
							},
						},
					},
					Input: []provider.InputField{
						{Name: spec.ProbeFieldText, Kind: provider.FieldKindText, Value: "cracked screen", Trust: provider.TrustUntrusted},
					},
				},
				MockResponse: conformance.MockHTTPResponse{
					StatusCode: http.StatusOK,
					RawBody:    `{"answers":{"is_damaged":{"type":"noul","noul":0.99,"confidence":0.99}},"usage":{"total_input_tokens":36,"total_output_tokens":0}}`,
				},
				ExpectResult: &conformance.ExpectedResult{
					ResolvedModel: "",
					HTTPStatus:    http.StatusOK,
					Usage:         provider.Usage{InputTokens: 36, OutputTokens: 0},
					Notes:         []string{provider.NoteModelUnreported},
					Answers: map[string]conformance.ExpectedAnswer{
						"is_damaged": {
							Primitive: spec.PrimitiveBinary,
							Status:    provider.AnswerStatusAnswered,
							Bool:      &boolTrue,
							Distribution: map[string]float64{
								"true":  0.99,
								"false": 0.01,
							},
							NativeMetrics: map[string]metrics.Metric{
								geminidecisions.NativeMetricConfidence: {
									Value:  0.99,
									Unit:   metrics.UnitFraction,
									Min:    0,
									Max:    1,
									Source: metrics.SourceProviderDoc,
								},
							},
							Notes: []string{"clamped_0.01_0.99"},
						},
					},
				},
			},
		},
	}

	raw, err := json.MarshalIndent(bundle, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(tmpFile, raw, 0600))

	loaded := conformance.LoadRecordedBundle(t, tmpFile)
	adapter, ok := provider.Lookup(geminidecisions.AdapterName)
	require.True(t, ok)
	conformance.RunBundle(t, adapter, loaded, conformance.SuiteConfig{
		Auth:             egress.HeaderPlacement(geminidecisions.HeaderAPIKey),
		ForbiddenHeaders: []string{"Authorization"},
	})
}

func TestCaptureScrubAndProbeSpecsOffline(t *testing.T) {
	const fakeSecret = "AIzaSyDummyTestKey1234567890abcdef"
	scrubbed := conformance.ScrubSecretText(
		"failed with key "+fakeSecret+" and Bearer secretToken12345 for user@example.com",
		fakeSecret,
	)
	assert.NotContains(t, scrubbed, fakeSecret)
	assert.NotContains(t, scrubbed, "secretToken12345")
	assert.NotContains(t, scrubbed, "user@example.com")
	assert.Contains(t, scrubbed, "[REDACTED]")
	assert.Contains(t, scrubbed, "[REDACTED_EMAIL]")

	hdrs := http.Header{
		"Content-Type":  {"application/json; charset=utf-8"},
		"Retry-After":   {"5"},
		"Set-Cookie":    {"session=secret"},
		"X-Request-Id":  {"req-123"},
		"Authorization": {"Bearer secret"},
	}
	cleanHdrs := conformance.ScrubResponseHeaders(hdrs)
	assert.Equal(t, map[string]string{
		"Content-Type": "application/json; charset=utf-8",
		"Retry-After":  "5",
	}, cleanHdrs)

	require.NoError(t, conformance.AssertFixtureBytesSecretFree([]byte(`{"status":"ok"}`), fakeSecret))
	require.Error(t, conformance.AssertFixtureBytesSecretFree([]byte(`{"leak":"`+fakeSecret+`"}`), fakeSecret))
	require.Error(t, conformance.AssertFixtureBytesSecretFree([]byte(`{"leak":"AIzaSyAnotherKeyValue9876543210"}`)))
	require.Error(t, conformance.AssertFixtureBytesSecretFree([]byte(`{"hdr":"X-Goog-Api-Key"}`)))

	summary, err := conformance.InspectGeminiLiveResponse([]byte(`{
		"model": "gemini-decision-2-001",
		"answers": {
			"is_damaged": {"type": "noul", "noul": 0.99, "confidence": 0.99}
		},
		"usage": {"total_input_tokens": "42", "total_output_tokens": 0}
	}`))
	require.NoError(t, err)
	assert.True(t, summary.HasTopLevelModel)
	assert.Equal(t, "gemini-decision-2-001", summary.TopLevelModel)
	assert.Equal(t, "string", summary.UsageFieldTypes["total_input_tokens"])
	assert.Equal(t, "number", summary.UsageFieldTypes["total_output_tokens"])
	assert.Equal(t, "noul", summary.AnswerTypes["is_damaged"])
	assert.True(t, summary.HasConfidence["is_damaged"])
	assert.False(t, summary.HasPromptBlock)

	// Verify all Decision 2 probe specs are well-formed and pass adapter.Validate where applicable.
	adapter := geminidecisions.New()
	probes := conformance.BuildGeminiDecision2ProbeSpecs(geminidecisions.KnownModelGeminiDecision2)
	require.Len(t, probes, 8)
	for _, p := range probes {
		assert.NotEmpty(t, p.Name)
		assert.NotEmpty(t, p.FixtureID)
		if p.Kind == conformance.GeminiProbeKindRawError {
			assert.NotEmpty(t, p.RawBody)
			continue
		}
		inst := provider.InstanceView{Name: "probe-check", Model: p.Model}
		require.NoError(t, adapter.Validate(inst, p.Request.Rule), "probe %s rule must validate", p.Name)
	}
}
