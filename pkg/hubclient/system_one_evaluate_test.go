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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSystemOneEvaluate_SuccessAndRequestFields(t *testing.T) {
	const rawResp = `{"v":1,"eval_id":"eval-123","class":"success","outcome":{"kind":"judgment_bool","bool":true},"answers":{"q1":{"primitive":"binary","status":"ok","required":true,"bool":true}},"usage":{"input_tokens":12,"output_tokens":3},"timing":{"elapsed_ms":42},"instance":{"name":"gemini-flash","revision":2,"adapter":"gemini_decisions","configured_model":"gemini-2.5-flash","resolved_model":"gemini-2.5-flash"},"input":{"fields":[{"name":"input.text","bytes":5}],"sha256":"abc"}}`

	var gotMethod, gotPath string
	var gotBody SystemOneEvaluateRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.EscapedPath()
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(body, &gotBody))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, rawResp)
	}))
	defer srv.Close()

	c, err := New(srv.URL, WithTransportAuth(nil, 0))
	require.NoError(t, err)

	txt := "hello"
	resp, err := c.SystemOne().Evaluate(context.Background(), "proj/1", &SystemOneEvaluateRequest{
		// Leave V=0 to confirm client always sends v: 1.
		Rule:      json.RawMessage(`{"dialect":"system_one","spec":{"version":1}}`),
		Input:     &SystemOneEvaluateInput{Text: &txt},
		Instance:  "gemini-flash",
		TimeoutMS: 2500,
	})
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/api/v1/projects/proj%2F1/system-one/evaluations", gotPath)
	assert.Equal(t, SystemOneEvaluateVersion, gotBody.V)
	assert.Equal(t, "gemini-flash", gotBody.Instance)
	assert.Equal(t, 2500, gotBody.TimeoutMS)
	require.NotNil(t, gotBody.Input)
	require.NotNil(t, gotBody.Input.Text)
	assert.Equal(t, "hello", *gotBody.Input.Text)

	assert.Equal(t, 1, resp.V)
	assert.Equal(t, "eval-123", resp.EvalID)
	assert.Equal(t, "success", resp.Class)
	assert.Equal(t, rawResp, string(resp.RawBody))
}

func TestSystemOneEvaluate_RefusesUnknownResponseVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "v0", body: `{"v":0,"eval_id":"e1","class":"success"}`},
		{name: "v2", body: `{"v":2,"eval_id":"e1","class":"success"}`},
		{name: "missing_v", body: `{"eval_id":"e1","class":"success"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			c, err := New(srv.URL, WithTransportAuth(nil, 0))
			require.NoError(t, err)

			resp, err := c.SystemOne().Evaluate(context.Background(), "proj-1", &SystemOneEvaluateRequest{
				Rule: json.RawMessage(`{"dialect":"system_one"}`),
			})
			assert.Nil(t, resp)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unsupported evaluation response version")
		})
	}
}

func TestSystemOneEvaluate_APIErrorPreservesRawBodyAndRetryAfter(t *testing.T) {
	const errBody = `{"error":{"code":"rate_limited","message":"too many requests"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, errBody)
	}))
	defer srv.Close()

	c, err := New(srv.URL, WithTransportAuth(nil, 0))
	require.NoError(t, err)

	_, err = c.SystemOne().Evaluate(context.Background(), "proj-1", &SystemOneEvaluateRequest{
		Rule: json.RawMessage(`{"dialect":"system_one"}`),
	})
	require.Error(t, err)

	var evalErr *SystemOneEvaluateAPIError
	require.True(t, errors.As(err, &evalErr))
	assert.Equal(t, errBody, string(evalErr.RawBody))
	assert.Equal(t, "17", evalErr.RetryAfter)

	var apiErr *apiclient.APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
	assert.Equal(t, "rate_limited", apiErr.Code)
	assert.Equal(t, 17, apiErr.RetryAfterSeconds)
}

func TestSystemOneEvaluate_NoRetryOn5xxOrCancellation(t *testing.T) {
	t.Run("no_retry_on_500", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"code":"internal_error","message":"boom"}}`)
		}))
		defer srv.Close()

		c, err := New(srv.URL, WithTransportAuth(nil, 0), WithRetry(3, time.Millisecond))
		require.NoError(t, err)

		_, err = c.SystemOne().Evaluate(context.Background(), "proj-1", &SystemOneEvaluateRequest{
			Rule: json.RawMessage(`{"dialect":"system_one"}`),
		})
		require.Error(t, err)
		assert.Equal(t, int32(1), calls.Load(), "Evaluate must never retry")
	})

	t.Run("cancellation_aborts_without_retry", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			close(started)
			<-r.Context().Done()
			w.WriteHeader(http.StatusRequestTimeout)
		}))
		defer srv.Close()
		defer srv.CloseClientConnections()

		c, err := New(srv.URL, WithTransportAuth(nil, 0), WithRetry(3, time.Millisecond))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, callErr := c.SystemOne().Evaluate(ctx, "proj-1", &SystemOneEvaluateRequest{
				Rule: json.RawMessage(`{"dialect":"system_one"}`),
			})
			errCh <- callErr
		}()

		<-started
		cancel()

		err = <-errCh
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int32(1), calls.Load(), "cancelled Evaluate must not retry")
	})
}
