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
	"net/url"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// SystemOneEvaluationInstancesResponse is the v1 response body for
// GET /api/v1/projects/{projectId}/system-one/evaluation-instances
// (ptone/scion#10139, design §4.7).
type SystemOneEvaluationInstancesResponse struct {
	V         int                               `json:"v"`
	Instances []SystemOneEvaluationInstanceItem `json:"instances"`

	// RawBody holds the exact response body bytes returned by the Hub when
	// decoded via SystemOneService.ListEvaluationInstances. Not serialized.
	RawBody json.RawMessage `json:"-"`
}

// SystemOneEvaluationInstanceItem is the credential-free discovery projection
// of one System One provider instance enabled for standalone evaluation.
type SystemOneEvaluationInstanceItem struct {
	Name         string                                `json:"name"`
	Adapter      string                                `json:"adapter"`
	Model        string                                `json:"model,omitempty"`
	Revision     int64                                 `json:"revision"`
	IsDefault    bool                                  `json:"is_default"`
	Capabilities SystemOneEvaluationInstanceCapability `json:"capabilities"`
}

// SystemOneEvaluationInstanceCapability carries the credential-free capability
// summary for a discoverable evaluation instance.
type SystemOneEvaluationInstanceCapability struct {
	Primitives             []string                          `json:"primitives"`
	MaxQuestionsPerRequest int                               `json:"max_questions_per_request"`
	MaxInputTokens         int                               `json:"max_input_tokens"`
	ReturnsDistribution    bool                              `json:"returns_distribution"`
	NativeMetrics          []SystemOneEvaluationNativeMetric `json:"native_metrics"`
}

// SystemOneEvaluationNativeMetric is the caller-safe projection of a
// provider-native metric declaration.
type SystemOneEvaluationNativeMetric struct {
	Name        string  `json:"name"`
	Unit        string  `json:"unit"`
	Min         float64 `json:"min"`
	Max         float64 `json:"max"`
	HigherMeans string  `json:"higher_means,omitempty"`
}

func projectSystemOneEvaluationInstancesPath(projectID string) string {
	return "/api/v1/projects/" + url.PathEscape(projectID) + "/system-one/evaluation-instances"
}

// ListEvaluationInstances calls
// GET /api/v1/projects/{projectId}/system-one/evaluation-instances, refusing
// any response whose v is not 1 and preserving raw response/error bodies for
// CLI --json output.
func (s *systemOneService) ListEvaluationInstances(ctx context.Context, projectID string) (*SystemOneEvaluationInstancesResponse, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, errors.New("project ID is required")
	}

	resp, err := s.c.get(ctx, projectSystemOneEvaluationInstancesPath(projectID), nil)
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
		return nil, fmt.Errorf("failed to read evaluation instances response: %w", err)
	}
	if len(rawBody) > maxSystemOneEvaluateResponseBytes {
		return nil, fmt.Errorf("evaluation instances response exceeds maximum size of %d bytes", maxSystemOneEvaluateResponseBytes)
	}
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("failed to decode evaluation instances response: %w", apiclient.ErrNoContent)
	}

	var out SystemOneEvaluationInstancesResponse
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, fmt.Errorf("failed to decode evaluation instances response: %w", err)
	}
	if out.V != SystemOneEvaluateVersion {
		return nil, fmt.Errorf("unsupported evaluation instances response version %d (expected %d)", out.V, SystemOneEvaluateVersion)
	}
	out.RawBody = json.RawMessage(trimmed)
	return &out, nil
}
