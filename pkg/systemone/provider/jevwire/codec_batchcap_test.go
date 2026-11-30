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

package jevwire_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/jevwire"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeJevMixedQuestions(n int) []spec.Question {
	qs := make([]spec.Question, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("q%d", i+1)
		if i%2 == 0 {
			qs[i] = spec.Question{
				ID:           id,
				Type:         spec.PrimitiveBinary,
				Instructions: fmt.Sprintf("Is item %d compliant?", i+1),
			}
		} else {
			qs[i] = spec.Question{
				ID:           id,
				Type:         spec.PrimitiveChoice,
				Instructions: fmt.Sprintf("Classify item %d.", i+1),
				Options: []spec.Option{
					{ID: "low", Description: "Low risk"},
					{ID: "high", Description: "High risk"},
				},
			}
		}
	}
	return qs
}

func buildJevResponseJSON(model string, qs []spec.Question, inputTokens, outputTokens int) []byte {
	answers := make(map[string]any, len(qs))
	for _, q := range qs {
		if q.Type == spec.PrimitiveBinary {
			answers[q.ID] = map[string]any{
				"type": "noul",
				"noul": 0.8,
			}
		} else {
			answers[q.ID] = map[string]any{
				"type":          "choice",
				"choice":        "low",
				"confidence":    0.6,
				"probabilities": map[string]float64{"low": 0.8, "high": 0.2},
			}
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"model":   model,
		"answers": answers,
		"usage": map[string]any{
			"input_tokens":  inputTokens,
			"output_tokens": outputTokens,
		},
	})
	return raw
}

// TestCodec_RequestCapDecoupled verifies A2.1 §8.5/§9.2 and O-6 for jevwire:
//   - codec accepts 8, 9, 16, 17, 32 questions (both whole-spec and subset) and
//     refuses 33 (clamped to MaxBatchQuestionsCeiling=32 even when profile declares 64);
//   - a profile declaring a smaller cap (16) enforces 16 and refuses 17;
//   - mixed binary/choice round-trip and usage accounting work at 16;
//   - duplicate, missing, and extra response IDs fail closed with FailMalformedResponse;
//   - cancellation surfaces FailCanceled;
//   - Adapter.Validate still refuses a single 9-question authored spec.
func TestCodec_RequestCapDecoupled(t *testing.T) {
	adapter := jevwire.NewTypeSafe()
	profile := jevwire.TypeSafeProfile()
	inst := provider.InstanceView{
		Name:  "ts-test",
		Model: "jev-1.14.0",
	}

	t.Run("authoring_validator_still_rejects_9_questions", func(t *testing.T) {
		rule := spec.Spec{
			Version:   spec.CurrentVersion,
			Form:      spec.FormPortable,
			Questions: makeJevMixedQuestions(9),
		}
		err := adapter.Validate(inst, rule)
		require.Error(t, err, "per-spec limit (8) must remain enforced by authoring validator")
	})

	t.Run("boundaries_8_9_16_17_32_and_33", func(t *testing.T) {
		for _, n := range []int{8, 9, 16, 17, 32} {
			qs := makeJevMixedQuestions(n)
			subset := make([]string, n)
			for i, q := range qs {
				subset[i] = q.ID
			}
			_, got, err := jevwire.EncodeRequest(inst.Model, provider.ModelRequest{
				Rule:  spec.Spec{Form: spec.FormPortable, Questions: qs},
				Input: []provider.InputField{{Name: "body", Kind: provider.FieldKindText, Value: "hello", Trust: provider.TrustUntrusted}},
			})
			require.NoError(t, err, "whole-spec n=%d should succeed", n)
			assert.Len(t, got, n)

			_, gotSub, err := jevwire.EncodeRequest(inst.Model, provider.ModelRequest{
				Rule:      spec.Spec{Form: spec.FormPortable, Questions: qs},
				Questions: subset,
				Input:     []provider.InputField{{Name: "body", Kind: provider.FieldKindText, Value: "hello", Trust: provider.TrustUntrusted}},
			})
			require.NoError(t, err, "subset n=%d should succeed", n)
			assert.Len(t, gotSub, n)
		}

		// 33 exceeds MaxBatchQuestionsCeiling (32) -> rejected before any HTTP call.
		qs33 := makeJevMixedQuestions(33)
		var httpCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		instSrv := inst
		instSrv.Endpoint = srv.URL
		_, err := adapter.Invoke(context.Background(), srv.Client(), instSrv, provider.ModelRequest{
			Rule:  spec.Spec{Form: spec.FormPortable, Questions: qs33},
			Input: []provider.InputField{{Name: "body", Kind: provider.FieldKindText, Value: "hello", Trust: provider.TrustUntrusted}},
		})
		require.Error(t, err)
		var pErr *provider.ProviderError
		require.ErrorAs(t, err, &pErr)
		assert.Equal(t, provider.FailInvalidRequest, pErr.Reason)
		assert.Equal(t, int32(0), httpCalls.Load(), "33-question request must fail before any HTTP call")
	})

	t.Run("smaller_profile_cap_16_refuses_17", func(t *testing.T) {
		p16 := jevwire.TypeSafeProfile()
		p16.Capabilities.MaxQuestionsPerRequest = 16
		a16 := jevwire.NewAdapter(p16)

		var httpCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		instSrv := inst
		instSrv.Endpoint = srv.URL
		_, err := a16.Invoke(context.Background(), srv.Client(), instSrv, provider.ModelRequest{
			Rule:  spec.Spec{Form: spec.FormPortable, Questions: makeJevMixedQuestions(17)},
			Input: []provider.InputField{{Name: "body", Kind: provider.FieldKindText, Value: "hello", Trust: provider.TrustUntrusted}},
		})
		require.Error(t, err)
		var pErr *provider.ProviderError
		require.ErrorAs(t, err, &pErr)
		assert.Equal(t, provider.FailInvalidRequest, pErr.Reason)
		assert.Equal(t, int32(0), httpCalls.Load())
	})

	t.Run("mixed_binary_choice_roundtrip_and_accounting_at_16", func(t *testing.T) {
		qs := makeJevMixedQuestions(16)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(buildJevResponseJSON("jev-1.14.0", qs, 350, 48))
		}))
		defer srv.Close()

		instSrv := inst
		instSrv.Endpoint = srv.URL
		res, err := adapter.Invoke(context.Background(), srv.Client(), instSrv, provider.ModelRequest{
			Rule:  spec.Spec{Form: spec.FormPortable, Questions: qs},
			Input: []provider.InputField{{Name: "body", Kind: provider.FieldKindText, Value: "hello", Trust: provider.TrustUntrusted}},
		})
		require.NoError(t, err)
		assert.Len(t, res.Answers, 16)
		assert.Equal(t, "jev-1.14.0", res.ResolvedModel)
		assert.Equal(t, 350, res.Usage.InputTokens)
		assert.Equal(t, 48, res.Usage.OutputTokens)
	})

	t.Run("duplicate_missing_extra_response_ids_fail_malformed", func(t *testing.T) {
		qs := makeJevMixedQuestions(10)

		missingBody := buildJevResponseJSON("jev-1.14.0", qs[:9], 100, 10)
		_, err := jevwire.DecodeResponse(profile, qs, http.StatusOK, "req-1", missingBody)
		var pErr *provider.ProviderError
		require.True(t, errors.As(err, &pErr))
		assert.Equal(t, provider.FailMalformedResponse, pErr.Reason)

		extraBody := buildJevResponseJSON("jev-1.14.0", makeJevMixedQuestions(11), 100, 10)
		_, err = jevwire.DecodeResponse(profile, qs, http.StatusOK, "req-2", extraBody)
		require.True(t, errors.As(err, &pErr))
		assert.Equal(t, provider.FailMalformedResponse, pErr.Reason)

		dupBody := []byte(`{"model":"jev-1.14.0","answers":{"q1":{"type":"noul","noul":0.8},"q1":{"type":"noul","noul":0.2}},"usage":{"input_tokens":10,"output_tokens":2}}`)
		_, err = jevwire.DecodeResponse(profile, qs[:2], http.StatusOK, "req-3", dupBody)
		require.True(t, errors.As(err, &pErr))
		assert.Equal(t, provider.FailMalformedResponse, pErr.Reason)
	})

	t.Run("cancellation", func(t *testing.T) {
		qs := makeJevMixedQuestions(16)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			w.WriteHeader(http.StatusRequestTimeout)
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		instSrv := inst
		instSrv.Endpoint = srv.URL
		_, err := adapter.Invoke(ctx, srv.Client(), instSrv, provider.ModelRequest{
			Rule:  spec.Spec{Form: spec.FormPortable, Questions: qs},
			Input: []provider.InputField{{Name: "body", Kind: provider.FieldKindText, Value: "hello", Trust: provider.TrustUntrusted}},
		})
		require.Error(t, err)
		var pErr *provider.ProviderError
		require.ErrorAs(t, err, &pErr)
		assert.Equal(t, provider.FailCanceled, pErr.Reason)
	})
}
