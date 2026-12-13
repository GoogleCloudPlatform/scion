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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runSystemOneInstancesCLIForTest(
	t *testing.T,
	ctx context.Context,
	handler http.HandlerFunc,
	projectID string,
	args []string,
) (stdout, stderr string, err error) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origLoader := systemOneInstancesClientLoader
	origOutputFormat, origJSON := outputFormat, outputJSONFlag
	systemOneInstancesClientLoader = func(_ *cobra.Command, _ bool) (hubclient.SystemOneService, string, error) {
		return client.SystemOne(), projectID, nil
	}
	outputFormat, outputJSONFlag = "", false
	t.Cleanup(func() {
		systemOneInstancesClientLoader = origLoader
		outputFormat, outputJSONFlag = origOutputFormat, origJSON
	})

	cmd := newSystemOneInstancesCmd()
	cmd.Flags().BoolVar(&outputJSONFlag, "json", false, "")
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetContext(ctx)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true

	err = cmd.Execute()
	return outBuf.String(), errBuf.String(), err
}

func TestSystemOneInstancesCLI_HumanTableAndJSONOutput(t *testing.T) {
	const rawBody = `{"v":1,"instances":[{"name":"gemini-main","adapter":"gemini_decisions","model":"gemini-decision-1","revision":2,"is_default":true,"capabilities":{"primitives":["binary","choice"],"max_questions_per_request":8,"max_input_tokens":262144,"returns_distribution":true,"native_metrics":[{"name":"gemini.confidence","unit":"fraction","min":0,"max":1,"higher_means":"more_probable_top_outcome"}]}},{"name":"typesafe-sec","adapter":"typesafe","model":"jev-1.14.0","revision":1,"is_default":false,"capabilities":{"primitives":["binary"],"max_questions_per_request":8,"max_input_tokens":32768,"returns_distribution":false,"native_metrics":[]}}]}`

	handler := func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/projects/proj-s2/system-one/evaluation-instances", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(rawBody))
	}

	// Human table mode.
	stdout, _, err := runSystemOneInstancesCLIForTest(t, context.Background(), handler, "proj-s2", nil)
	require.NoError(t, err)
	assert.Contains(t, stdout, "NAME")
	assert.Contains(t, stdout, "ADAPTER")
	assert.Contains(t, stdout, "MAX_QUESTIONS")
	assert.Contains(t, stdout, "gemini-main")
	assert.Contains(t, stdout, "gemini_decisions")
	assert.Contains(t, stdout, "gemini-decision-1")
	assert.Contains(t, stdout, "binary,choice")
	assert.Contains(t, stdout, "262144")
	assert.Contains(t, stdout, "typesafe-sec")

	// --json mode prints exact v1 response body.
	stdout, _, err = runSystemOneInstancesCLIForTest(t, context.Background(), handler, "proj-s2", []string{"--json"})
	require.NoError(t, err)
	assert.Equal(t, rawBody+"\n", stdout)

	// Empty list human output.
	emptyHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"v":1,"instances":[]}`))
	}
	stdout, _, err = runSystemOneInstancesCLIForTest(t, context.Background(), emptyHandler, "proj-s2", nil)
	require.NoError(t, err)
	assert.Contains(t, stdout, "No System One instances are enabled")
}

func TestSystemOneInstancesCLI_ExitCodesAndRefusalJSON(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		wantExit   int
	}{
		{
			name:     "401_unauthorized",
			status:   http.StatusUnauthorized,
			body:     `{"error":{"code":"unauthorized","message":"auth required"}}`,
			wantExit: 5,
		},
		{
			name:     "403_not_enabled",
			status:   http.StatusForbidden,
			body:     `{"error":{"code":"evaluation_not_enabled","message":"standalone System One evaluation is not enabled"}}`,
			wantExit: 5,
		},
		{
			name:     "404_experiment_off",
			status:   http.StatusNotFound,
			body:     `{"error":{"code":"not_found","message":"Endpoint not found"}}`,
			wantExit: 5,
		},
		{
			name:       "429_rate_limited",
			status:     http.StatusTooManyRequests,
			retryAfter: "12",
			body:       `{"error":{"code":"rate_limited","message":"too many requests"}}`,
			wantExit:   75,
		},
		{
			name:     "500_server_error",
			status:   http.StatusInternalServerError,
			body:     `{"error":{"code":"runtime_error","message":"boom"}}`,
			wantExit: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}

			// Human mode.
			_, _, err := runSystemOneInstancesCLIForTest(t, context.Background(), handler, "proj-s2", nil)
			require.Error(t, err)
			assert.Equal(t, tc.wantExit, exitCodeFor(err))
			if tc.retryAfter != "" {
				assert.Contains(t, err.Error(), "Retry-After: "+tc.retryAfter)
			}

			// --json mode prints error JSON on stdout and sets jsonReportedError.
			stdout, stderr, err := runSystemOneInstancesCLIForTest(t, context.Background(), handler, "proj-s2", []string{"--json"})
			require.Error(t, err)
			assert.Equal(t, tc.wantExit, exitCodeFor(err))
			var reported *jsonReportedError
			assert.True(t, errors.As(err, &reported), "refusal with --json must be marked reportedInJSON")
			assert.Equal(t, tc.body+"\n", stdout)
			if tc.retryAfter != "" {
				assert.Contains(t, stderr, "Retry-After: "+tc.retryAfter)
			}
		})
	}

	// Transport error -> exit 1.
	t.Run("transport_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		closedURL := srv.URL
		srv.Close()

		client, err := hubclient.New(closedURL)
		require.NoError(t, err)

		origLoader := systemOneInstancesClientLoader
		systemOneInstancesClientLoader = func(_ *cobra.Command, _ bool) (hubclient.SystemOneService, string, error) {
			return client.SystemOne(), "proj-s2", nil
		}
		t.Cleanup(func() { systemOneInstancesClientLoader = origLoader })

		cmd := newSystemOneInstancesCmd()
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		err = cmd.Execute()
		require.Error(t, err)
		assert.Equal(t, 1, exitCodeFor(err))
	})

	// Unknown response version -> exit 1.
	t.Run("unknown_response_version", func(t *testing.T) {
		handler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"v":2,"instances":[]}`))
		}
		stdout, _, err := runSystemOneInstancesCLIForTest(t, context.Background(), handler, "proj-s2", []string{"--json"})
		require.Error(t, err)
		assert.Equal(t, 1, exitCodeFor(err))
		assert.Empty(t, stdout)
	})
}

func TestSystemOneInstancesCLI_AgentModeAndWindowsGate(t *testing.T) {
	assert.True(t, agentAllowed["system-one"], "system-one must be allowed in agent mode (D7(a))")
	assert.True(t, agentAllowed["system-one.instances"], "system-one.instances must be allowed in agent mode (D7(a))")

	agentRoot, _ := gateTestTree(t)
	applyModeRestrictions(agentRoot, ModeAgent)
	found, _, err := agentRoot.Find([]string{"system-one", "instances"})
	require.NoError(t, err)
	assert.Equal(t, "instances", found.Name())

	assert.True(t, windowsAllowed["system-one"], "system-one must be allowed on Windows")
	assert.True(t, windowsAllowed["system-one.instances"], "system-one.instances must be allowed on Windows")

	winRoot, _ := gateTestTree(t)
	applyPlatformRestrictions(winRoot, "windows")
	winFound, _, err := winRoot.Find([]string{"system-one", "instances"})
	require.NoError(t, err)
	assert.Nil(t, windowsRefusal(winFound), "system-one instances must not be gated on Windows")
}

// TestSystemOneEvaluationInstancesTypesMatchHub pins JSON field parity between
// the server v1 discovery response structs in pkg/hub and the client mirror
// types in pkg/hubclient.
func TestSystemOneEvaluationInstancesTypesMatchHub(t *testing.T) {
	var collectJSONFields func(rt reflect.Type, prefix string, out map[string]string)
	collectJSONFields = func(rt reflect.Type, prefix string, out map[string]string) {
		for rt.Kind() == reflect.Pointer {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name := strings.Split(tag, ",")[0]
			if name == "" {
				name = f.Name
			}
			full := name
			if prefix != "" {
				full = prefix + "." + name
			}
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft == reflect.TypeOf(json.RawMessage{}) {
				out[full] = "json.RawMessage"
				continue
			}
			switch ft.Kind() {
			case reflect.Struct:
				out[full] = "struct"
				collectJSONFields(ft, full, out)
			case reflect.Slice:
				elem := ft.Elem()
				for elem.Kind() == reflect.Pointer {
					elem = elem.Elem()
				}
				if elem.Kind() == reflect.Struct {
					out[full] = "[]struct"
					collectJSONFields(elem, full+"[]", out)
				} else {
					out[full] = "[]" + elem.Kind().String()
				}
			default:
				out[full] = ft.Kind().String()
			}
		}
	}

	hubFields := make(map[string]string)
	clientFields := make(map[string]string)
	collectJSONFields(reflect.TypeOf(hub.SystemOneEvaluationInstancesResponse{}), "", hubFields)
	collectJSONFields(reflect.TypeOf(hubclient.SystemOneEvaluationInstancesResponse{}), "", clientFields)
	assert.Equal(t, hubFields, clientFields, "hub and hubclient discovery response JSON fields must match")
}

func TestSystemOneInstancesCLI_JSONErrorRequestID(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "req-inst-403")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"evaluation_not_enabled","message":"standalone System One evaluation is not enabled for agent callers in this project (project setting systemOneEvaluation is off)"}}`))
	}

	stdout, _, err := runSystemOneInstancesCLIForTest(t, context.Background(), handler, "proj-s3", []string{"--json"})
	require.Error(t, err)
	assert.Equal(t, 5, exitCodeFor(err))
	var reported *jsonReportedError
	assert.True(t, errors.As(err, &reported), "refusal with --json must be marked reportedInJSON")

	var decoded map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &decoded), "stdout=%s", stdout)
	assert.Equal(t, "evaluation_not_enabled", decoded["error"]["code"])
	assert.Equal(t, "req-inst-403", decoded["error"]["request_id"])
}
