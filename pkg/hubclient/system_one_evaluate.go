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

package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	systemonemetrics "github.com/GoogleCloudPlatform/scion/pkg/systemone/metrics"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
)

const (
	// SystemOneEvaluateVersion is the v1 API version for
	// POST /api/v1/projects/{projectId}/system-one/evaluations.
	SystemOneEvaluateVersion = 1

	// maxSystemOneEvaluateResponseBytes bounds the response body read from the
	// Hub so a misbehaving server cannot cause unbounded memory allocation.
	maxSystemOneEvaluateResponseBytes = 1024 * 1024

	// maxSystemOneEvaluateErrorBodyBytes bounds error response bodies read from
	// the Hub (matching apiclient.ParseErrorResponse).
	maxSystemOneEvaluateErrorBodyBytes = 64 * 1024
)

// SystemOneEvaluateRequest is the v1 request body for
// POST /api/v1/projects/{projectId}/system-one/evaluations.
type SystemOneEvaluateRequest struct {
	V         int                     `json:"v"`
	Rule      json.RawMessage         `json:"rule"`
	Kind      string                  `json:"kind,omitempty"`
	Input     *SystemOneEvaluateInput `json:"input,omitempty"`
	Instance  string                  `json:"instance,omitempty"`
	TimeoutMS int                     `json:"timeout_ms,omitempty"`
}

// LogValue omits rule text and untrusted input payloads if the request struct
// is ever passed to slog.
func (r SystemOneEvaluateRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int("v", r.V),
		slog.String("kind", r.Kind),
		slog.String("instance", r.Instance),
		slog.Int("timeout_ms", r.TimeoutMS),
		slog.Int("rule_bytes", len(r.Rule)),
	)
}

// SystemOneEvaluateInput carries the untrusted caller input fields bound into
// the evaluate@v1 content environment (input.text and input.json).
type SystemOneEvaluateInput struct {
	Text *string         `json:"text,omitempty"`
	JSON json.RawMessage `json:"json,omitempty"`
}

// LogValue omits input text and JSON content if logged via slog.
func (i SystemOneEvaluateInput) LogValue() slog.Value {
	textBytes := 0
	if i.Text != nil {
		textBytes = len(*i.Text)
	}
	return slog.GroupValue(
		slog.Int("text_bytes", textBytes),
		slog.Int("json_bytes", len(i.JSON)),
	)
}

// SystemOneEvaluateResponse is the v1 response body returned with HTTP 200
// whenever an evaluation ran, regardless of its class.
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

	// RawBody holds the exact response body bytes returned by the Hub when
	// decoded via SystemOneService.Evaluate. Not serialized as a JSON field.
	RawBody json.RawMessage `json:"-"`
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
	Fields []systemoneruntime.FieldFingerprint `json:"fields,omitempty"`
	SHA256 string                              `json:"sha256,omitempty"`
}

// SystemOneEvaluateAPIError wraps an *apiclient.APIError from the standalone
// evaluation endpoint while preserving the raw JSON error body (when present)
// and the raw Retry-After header value for CLI formatting.
type SystemOneEvaluateAPIError struct {
	*apiclient.APIError
	RawBody    []byte
	RetryAfter string
}

// Unwrap exposes the embedded *apiclient.APIError to errors.As.
func (e *SystemOneEvaluateAPIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.APIError
}

func projectSystemOneEvaluationsPath(projectID string) string {
	return "/api/v1/projects/" + url.PathEscape(projectID) + "/system-one/evaluations"
}

// Evaluate calls POST /api/v1/projects/{projectId}/system-one/evaluations using
// no-retry transport, always sending v: 1 and refusing any response whose v is
// not 1.
func (s *systemOneService) Evaluate(ctx context.Context, projectID string, req *SystemOneEvaluateRequest) (*SystemOneEvaluateResponse, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, errors.New("project ID is required")
	}
	if req == nil {
		return nil, errors.New("evaluate request is required")
	}

	payload := *req
	if payload.V == 0 {
		payload.V = SystemOneEvaluateVersion
	}
	if payload.V != SystemOneEvaluateVersion {
		return nil, fmt.Errorf("unsupported evaluation request version %d (expected %d)", payload.V, SystemOneEvaluateVersion)
	}

	resp, err := s.c.postNoRetry(ctx, projectSystemOneEvaluationsPath(projectID), &payload, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErrBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxSystemOneEvaluateErrorBodyBytes))
		respCopy := *resp
		respCopy.Body = io.NopCloser(bytes.NewReader(rawErrBody))
		apiErr := apiclient.ParseErrorResponse(&respCopy)
		return nil, &SystemOneEvaluateAPIError{
			APIError:   apiErr,
			RawBody:    rawErrBody,
			RetryAfter: strings.TrimSpace(resp.Header.Get("Retry-After")),
		}
	}

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxSystemOneEvaluateResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read evaluation response: %w", err)
	}
	if len(rawBody) > maxSystemOneEvaluateResponseBytes {
		return nil, fmt.Errorf("evaluation response exceeds maximum size of %d bytes", maxSystemOneEvaluateResponseBytes)
	}
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("failed to decode evaluation response: %w", apiclient.ErrNoContent)
	}

	var out SystemOneEvaluateResponse
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, fmt.Errorf("failed to decode evaluation response: %w", err)
	}
	if out.V != SystemOneEvaluateVersion {
		return nil, fmt.Errorf("unsupported evaluation response version %d (expected %d)", out.V, SystemOneEvaluateVersion)
	}
	out.RawBody = json.RawMessage(trimmed)
	return &out, nil
}
