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
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSystemOneListEvaluationInstances_SuccessAndPathEscape(t *testing.T) {
	const rawResp = `{"v":1,"instances":[{"name":"gemini-main","adapter":"gemini_decisions","model":"gemini-decision-1","revision":2,"is_default":true,"capabilities":{"primitives":["binary","choice"],"max_questions_per_request":8,"max_input_tokens":262144,"returns_distribution":true,"native_metrics":[{"name":"gemini.confidence","unit":"fraction","min":0,"max":1,"higher_means":"more_probable_top_outcome"}]}}]}`

	var gotMethod, gotEscapedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotEscapedPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(rawResp))
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	resp, err := c.SystemOne().ListEvaluationInstances(context.Background(), "proj/1")
	require.NoError(t, err)

	assert.Equal(t, http.MethodGet, gotMethod)
	assert.Equal(t, "/api/v1/projects/proj%2F1/system-one/evaluation-instances", gotEscapedPath)
	assert.Equal(t, 1, resp.V)
	require.Len(t, resp.Instances, 1)
	assert.Equal(t, "gemini-main", resp.Instances[0].Name)
	assert.True(t, resp.Instances[0].IsDefault)
	assert.Equal(t, 8, resp.Instances[0].Capabilities.MaxQuestionsPerRequest)
	assert.Equal(t, rawResp, string(resp.RawBody))

	// Empty projectID rejected client-side.
	_, err = c.SystemOne().ListEvaluationInstances(context.Background(), "   ")
	require.Error(t, err)
}

func TestSystemOneListEvaluationInstances_RefusesUnknownResponseVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "v0", body: `{"v":0,"instances":[]}`},
		{name: "v2", body: `{"v":2,"instances":[]}`},
		{name: "missing_v", body: `{"instances":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := New(srv.URL)
			require.NoError(t, err)

			resp, err := c.SystemOne().ListEvaluationInstances(context.Background(), "proj-1")
			require.Error(t, err)
			assert.Nil(t, resp)
			assert.Contains(t, err.Error(), "unsupported evaluation instances response version")
		})
	}
}

func TestSystemOneListEvaluationInstances_APIErrorPreservesRawBodyAndRetryAfter(t *testing.T) {
	const rawErr = `{"error":{"code":"evaluation_not_enabled","message":"standalone System One evaluation is not enabled"}}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "15")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(rawErr))
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	_, err = c.SystemOne().ListEvaluationInstances(context.Background(), "proj-1")
	require.Error(t, err)

	var evalErr *SystemOneEvaluateAPIError
	require.True(t, errors.As(err, &evalErr))
	assert.Equal(t, http.StatusForbidden, evalErr.StatusCode)
	assert.Equal(t, "evaluation_not_enabled", evalErr.Code)
	assert.Equal(t, "15", evalErr.RetryAfter)
	assert.Equal(t, rawErr, string(evalErr.RawBody))

	var apiErr *apiclient.APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}
