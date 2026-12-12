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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runSystemOneEvaluateForTest(
	t *testing.T,
	ctx context.Context,
	serverURL string,
	projectID string,
	args []string,
	stdin string,
	extraClientOpts ...hubclient.Option,
) (stdout, stderr string, err error) {
	t.Helper()

	stubNotOnGCE(t)

	prevLoader := systemOneEvaluateClientLoader
	prevOutputFormat, prevJSON := outputFormat, outputJSONFlag
	t.Cleanup(func() {
		systemOneEvaluateClientLoader = prevLoader
		outputFormat, outputJSONFlag = prevOutputFormat, prevJSON
	})
	outputFormat, outputJSONFlag = "", false

	opts := append([]hubclient.Option{hubclient.WithTransportAuth(nil, 0)}, extraClientOpts...)
	client, cErr := hubclient.New(serverURL, opts...)
	require.NoError(t, cErr)

	systemOneEvaluateClientLoader = func(_ *cobra.Command, _ bool) (hubclient.SystemOneService, string, error) {
		return client.SystemOne(), projectID, nil
	}

	cmd := newSystemOneEvaluateCmd()
	cmd.Flags().BoolVar(&outputJSONFlag, "json", false, "")
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	if stdin != "" {
		cmd.SetIn(strings.NewReader(stdin))
	}
	if ctx != nil {
		cmd.SetContext(ctx)
	}
	cmd.SetArgs(args)
	err = cmd.Execute()
	return outBuf.String(), errBuf.String(), err
}

func writeTempEvalFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

const testEvalEnvelopeJSON = `{"dialect":"system_one","spec":{"version":1,"binding":{"instance":"gemini-flash"},"questions":[{"id":"q1","type":"binary","prompt":"Is this ready?"}]},"inputs":["input.text"]}`
const testEvalBareSpecJSON = `{"version":1,"binding":{"instance":"gemini-flash"},"questions":[{"id":"q1","type":"binary","prompt":"Is this ready?"}]}`

func TestSystemOneEvaluateCLI_ClassExitCodesAndOutput(t *testing.T) {
	tests := []struct {
		name         string
		rawResp      string
		wantExitCode int
		wantInHuman  []string
	}{
		{
			name:         "success",
			rawResp:      `{"v":1,"eval_id":"eval-1","class":"success","outcome":{"kind":"judgment_bool","bool":true},"answers":{"q1":{"primitive":"binary","status":"ok","required":true,"bool":true}},"usage":{"input_tokens":15,"output_tokens":4},"timing":{"elapsed_ms":88},"instance":{"name":"gemini-flash"},"input":{"sha256":"abc"}}`,
			wantExitCode: 0,
			wantInHuman:  []string{"Class:    success", "Outcome:  judgment_bool (true)", "q1 (binary): true", "Elapsed:  88ms", "Tokens:   input=15 output=4"},
		},
		{
			name:         "uncertain",
			rawResp:      `{"v":1,"eval_id":"eval-2","class":"uncertain","reason":"low_confidence","answers":{"q1":{"primitive":"binary","status":"ok","required":true,"bool":false}},"usage":null,"timing":{"elapsed_ms":120},"instance":{"name":"gemini-flash"},"notes":["usage_unreported"],"input":{"sha256":"abc"}}`,
			wantExitCode: 2,
			wantInHuman:  []string{"Class:    uncertain", "Reason:   low_confidence", "q1 (binary): false", "Elapsed:  120ms", "Tokens:   unreported"},
		},
		{
			name:         "failed",
			rawResp:      `{"v":1,"eval_id":"eval-3","class":"failed","reason":"timeout","usage":null,"timing":{"elapsed_ms":3000},"instance":{"name":"gemini-flash"},"input":{"sha256":"abc"}}`,
			wantExitCode: 3,
			wantInHuman:  []string{"Class:    failed", "Reason:   timeout", "Elapsed:  3000ms", "Tokens:   unreported"},
		},
	}

	specFile := writeTempEvalFile(t, "rule.json", testEvalEnvelopeJSON)

	for _, tc := range tests {
		t.Run(tc.name+"_human", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.rawResp)
			}))
			defer srv.Close()

			stdout, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
				[]string{"--spec", specFile, "--text", "hello"}, "")

			if tc.wantExitCode == 0 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Equal(t, tc.wantExitCode, exitCodeFor(err))
				assert.False(t, isReportedInJSON(err))
			}
			for _, want := range tc.wantInHuman {
				assert.Contains(t, stdout, want)
			}
		})

		t.Run(tc.name+"_json", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.rawResp)
			}))
			defer srv.Close()

			stdout, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
				[]string{"--spec", specFile, "--text", "hello", "--json"}, "")

			assert.Equal(t, tc.rawResp+"\n", stdout, "--json output must equal the exact server response bytes")
			if tc.wantExitCode == 0 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Equal(t, tc.wantExitCode, exitCodeFor(err))
				assert.True(t, isReportedInJSON(err), "JSON mode must suppress duplicate stderr banner")
			}
		})
	}
}

func TestSystemOneEvaluateCLI_RefusalExitCodesAndJSON(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		retryAfter   string
		body         string
		wantExitCode int
	}{
		{
			name:         "400_validation",
			status:       http.StatusBadRequest,
			body:         `{"error":{"code":"invalid_rule","message":"bad spec"}}`,
			wantExitCode: 4,
		},
		{
			name:         "401_unauthorized",
			status:       http.StatusUnauthorized,
			body:         `{"error":{"code":"unauthorized","message":"authentication required"}}`,
			wantExitCode: 5,
		},
		{
			name:         "403_evaluation_not_enabled",
			status:       http.StatusForbidden,
			body:         `{"error":{"code":"evaluation_not_enabled","message":"not enabled"}}`,
			wantExitCode: 5,
		},
		{
			name:         "404_experiment_off",
			status:       http.StatusNotFound,
			body:         `{"error":{"code":"not_found","message":"Endpoint not found"}}`,
			wantExitCode: 5,
		},
		{
			name:         "429_rate_limited",
			status:       http.StatusTooManyRequests,
			retryAfter:   "12",
			body:         `{"error":{"code":"rate_limited","message":"too many requests"}}`,
			wantExitCode: 75,
		},
		{
			name:         "500_server_error",
			status:       http.StatusInternalServerError,
			body:         `{"error":{"code":"internal_error","message":"boom"}}`,
			wantExitCode: 1,
		},
	}

	specFile := writeTempEvalFile(t, "rule.json", testEvalEnvelopeJSON)

	for _, tc := range tests {
		t.Run(tc.name+"_human", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
				[]string{"--spec", specFile, "--text", "hello"}, "")

			require.Error(t, err)
			assert.Equal(t, tc.wantExitCode, exitCodeFor(err))
			assert.False(t, isReportedInJSON(err))
			if tc.retryAfter != "" {
				assert.Contains(t, err.Error(), "Retry-After: "+tc.retryAfter)
			}
		})

		t.Run(tc.name+"_json", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			stdout, stderr, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
				[]string{"--spec", specFile, "--text", "hello", "--json"}, "")

			require.Error(t, err)
			assert.Equal(t, tc.wantExitCode, exitCodeFor(err))
			assert.True(t, isReportedInJSON(err))
			assert.Equal(t, tc.body+"\n", stdout, "refusal JSON envelope must be printed to stdout")
			if tc.retryAfter != "" {
				assert.Contains(t, stderr, "Retry-After: "+tc.retryAfter)
			}
		})
	}

	t.Run("transport_error_exits_1", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), url, "proj-1",
			[]string{"--spec", specFile, "--text", "hello"}, "")
		require.Error(t, err)
		assert.Equal(t, 1, exitCodeFor(err))
	})
}

func TestSystemOneEvaluateCLI_JSONErrorRequestID(t *testing.T) {
	specFile := writeTempEvalFile(t, "rule.json", testEvalEnvelopeJSON)

	cases := []struct {
		name         string
		status       int
		retryAfter   string
		body         string
		requestID    string
		wantExitCode int
	}{
		{
			name:         "400_bad_request",
			status:       http.StatusBadRequest,
			body:         `{"error":{"code":"invalid_rule","message":"bad spec","details":{"path":"spec.version"}}}`,
			requestID:    "req-400-abc",
			wantExitCode: 4,
		},
		{
			name:         "403_evaluation_not_enabled",
			status:       http.StatusForbidden,
			body:         `{"error":{"code":"evaluation_not_enabled","message":"not enabled"}}`,
			requestID:    "req-403-def",
			wantExitCode: 5,
		},
		{
			name:         "404_not_found",
			status:       http.StatusNotFound,
			body:         `{"error":{"code":"not_found","message":"Endpoint not found"}}`,
			requestID:    "req-404-ghi",
			wantExitCode: 5,
		},
		{
			name:         "429_rate_limited",
			status:       http.StatusTooManyRequests,
			retryAfter:   "7",
			body:         `{"error":{"code":"rate_limited","message":"too many requests"}}`,
			requestID:    "req-429-jkl",
			wantExitCode: 75,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"_with_header", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-ID", tc.requestID)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			stdout, stderr, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
				[]string{"--spec", specFile, "--text", "hello", "--json"}, "")

			require.Error(t, err)
			assert.Equal(t, tc.wantExitCode, exitCodeFor(err))
			assert.True(t, isReportedInJSON(err))
			if tc.retryAfter != "" {
				assert.Contains(t, stderr, "Retry-After: "+tc.retryAfter)
			}

			var decoded map[string]map[string]any
			require.NoError(t, json.Unmarshal([]byte(stdout), &decoded))
			assert.Equal(t, tc.requestID, decoded["error"]["request_id"])
			assert.NotContains(t, stdout, `"requestId"`)
		})

		t.Run(tc.name+"_without_header", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			stdout, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
				[]string{"--spec", specFile, "--text", "hello", "--json"}, "")

			require.Error(t, err)
			assert.Equal(t, tc.wantExitCode, exitCodeFor(err))
			assert.Equal(t, tc.body+"\n", stdout, "without X-Request-ID, raw body must be preserved verbatim")
		})
	}

	t.Run("non_json_fallback_with_header", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("X-Request-ID", "req-502-fallback")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream gateway failed")
		}))
		defer srv.Close()

		stdout, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", specFile, "--text", "hello", "--json"}, "")

		require.Error(t, err)
		assert.Equal(t, 1, exitCodeFor(err))
		assert.True(t, isReportedInJSON(err))

		var decoded map[string]map[string]any
		require.NoError(t, json.Unmarshal([]byte(stdout), &decoded))
		assert.Equal(t, "internal_error", decoded["error"]["code"])
		assert.Equal(t, "upstream gateway failed", decoded["error"]["message"])
		assert.Equal(t, "req-502-fallback", decoded["error"]["request_id"])
		_, hasCamel := decoded["error"]["requestId"]
		assert.False(t, hasCamel)
	})
}

func TestSystemOneEvaluateCLI_UnknownResponseVersionRefused(t *testing.T) {
	specFile := writeTempEvalFile(t, "rule.json", testEvalEnvelopeJSON)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"v":2,"eval_id":"eval-future","class":"success"}`)
	}))
	defer srv.Close()

	stdout, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
		[]string{"--spec", specFile, "--text", "hello", "--json"}, "")

	require.Error(t, err)
	assert.Equal(t, 1, exitCodeFor(err))
	assert.Contains(t, err.Error(), "unsupported evaluation response version 2")
	assert.Empty(t, stdout, "unknown response v must not be printed as valid output")
}

func TestSystemOneEvaluateCLI_InputFormsWrappingAndFlags(t *testing.T) {
	const okResp = `{"v":1,"eval_id":"eval-ok","class":"success","timing":{"elapsed_ms":10},"instance":{"name":"inst-a"},"input":{"sha256":"xyz"}}`

	t.Run("bare_spec_wrapped_with_stdin_text_instance_and_timeout", func(t *testing.T) {
		var got hubclient.SystemOneEvaluateRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &got))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okResp)
		}))
		defer srv.Close()

		bareFile := writeTempEvalFile(t, "bare.json", testEvalBareSpecJSON)
		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", bareFile, "--text", "-", "--instance", "inst-a", "--timeout", "3s", "--json"},
			"stdin sample text")
		require.NoError(t, err)

		assert.Equal(t, 1, got.V, "request must always carry v: 1")
		assert.Equal(t, "inst-a", got.Instance)
		assert.Equal(t, 3000, got.TimeoutMS)
		require.NotNil(t, got.Input)
		require.NotNil(t, got.Input.Text)
		assert.Equal(t, "stdin sample text", *got.Input.Text)

		var env struct {
			Dialect string          `json:"dialect"`
			Spec    json.RawMessage `json:"spec"`
			Inputs  []string        `json:"inputs"`
		}
		require.NoError(t, json.Unmarshal(got.Rule, &env))
		assert.Equal(t, "system_one", env.Dialect)
		assert.Equal(t, []string{"input.text"}, env.Inputs)
		assert.JSONEq(t, testEvalBareSpecJSON, string(env.Spec))
	})

	t.Run("envelope_passthrough_with_input_file_text_and_json", func(t *testing.T) {
		var got hubclient.SystemOneEvaluateRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &got))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okResp)
		}))
		defer srv.Close()

		envFile := writeTempEvalFile(t, "env.json", testEvalEnvelopeJSON)
		inputFile := writeTempEvalFile(t, "input.json", `{"text":"hello","json":{"k":"v"}}`)

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", envFile, "--input", inputFile, "--json"}, "")
		require.NoError(t, err)

		assert.Equal(t, 1, got.V)
		assert.JSONEq(t, testEvalEnvelopeJSON, string(got.Rule), "envelope must pass through unchanged")
		require.NotNil(t, got.Input)
		require.NotNil(t, got.Input.Text)
		assert.Equal(t, "hello", *got.Input.Text)
		assert.JSONEq(t, `{"k":"v"}`, string(got.Input.JSON))
	})

	t.Run("bare_spec_wrapped_with_json_only_input", func(t *testing.T) {
		var got hubclient.SystemOneEvaluateRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &got))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okResp)
		}))
		defer srv.Close()

		bareFile := writeTempEvalFile(t, "bare.json", testEvalBareSpecJSON)
		inputFile := writeTempEvalFile(t, "input.json", `{"json":{"score":42}}`)

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", bareFile, "--input", inputFile}, "")
		require.NoError(t, err)

		var env struct {
			Inputs []string `json:"inputs"`
		}
		require.NoError(t, json.Unmarshal(got.Rule, &env))
		assert.Equal(t, []string{"input.json"}, env.Inputs)
	})
}

func TestSystemOneEvaluateCLI_InputJSONPassthroughAndYAML(t *testing.T) {
	const okResp = `{"v":1,"eval_id":"eval-ok","class":"success","timing":{"elapsed_ms":10},"instance":{"name":"inst-a"},"input":{"sha256":"xyz"}}`
	const rawNestedJSON = `{"zeta":1,"alpha":2,"middle":{"z_inner":true,"a_inner":false},"int53_plus":9007199254740993,"huge_int":123456789012345678901234567890,"precise":1.2345678901234567890123456789,"trailing_zero":10.5000}`
	const rawInputDoc = `{"text":"hello","json":` + rawNestedJSON + `}`

	captureRequest := func(t *testing.T) (*httptest.Server, *hubclient.SystemOneEvaluateRequest) {
		t.Helper()
		var got hubclient.SystemOneEvaluateRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &got))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okResp)
		}))
		t.Cleanup(srv.Close)
		return srv, &got
	}

	envFile := writeTempEvalFile(t, "env.json", testEvalEnvelopeJSON)

	t.Run("json_file_preserves_key_order_and_number_precision", func(t *testing.T) {
		srv, got := captureRequest(t)
		inputFile := writeTempEvalFile(t, "input.json", rawInputDoc)

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", envFile, "--input", inputFile, "--json"}, "")
		require.NoError(t, err)

		require.NotNil(t, got.Input)
		require.NotNil(t, got.Input.Text)
		assert.Equal(t, "hello", *got.Input.Text)
		assert.Equal(t, rawNestedJSON, string(got.Input.JSON),
			"JSON --input must preserve exact key order and numeric precision without YAML round-trip")
	})

	t.Run("json_stdin_preserves_key_order_and_number_precision", func(t *testing.T) {
		srv, got := captureRequest(t)

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", envFile, "--input", "-", "--json"}, rawInputDoc)
		require.NoError(t, err)

		require.NotNil(t, got.Input)
		require.NotNil(t, got.Input.Text)
		assert.Equal(t, "hello", *got.Input.Text)
		assert.Equal(t, rawNestedJSON, string(got.Input.JSON),
			"JSON on stdin --input - must preserve exact key order and numeric precision without YAML round-trip")
	})

	t.Run("json_file_invalid_json_does_not_fallback_to_yaml", func(t *testing.T) {
		srv, _ := captureRequest(t)
		// Valid YAML (trailing comma in flow mapping), invalid JSON.
		inputFile := writeTempEvalFile(t, "invalid.json", `{"text":"hello","json":{"a":1,}}`)

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", envFile, "--input", inputFile, "--json"}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --input")
	})

	t.Run("json_file_unknown_field_rejected", func(t *testing.T) {
		srv, _ := captureRequest(t)
		inputFile := writeTempEvalFile(t, "unknown.json", `{"text":"hello","unexpected":true}`)

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", envFile, "--input", inputFile, "--json"}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown field")
	})

	t.Run("json_file_trailing_data_rejected", func(t *testing.T) {
		srv, _ := captureRequest(t)
		inputFile := writeTempEvalFile(t, "trailing.json", `{"text":"a"}{"text":"b"}`)

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", envFile, "--input", inputFile, "--json"}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --input")
	})

	t.Run("yaml_file_converted_to_json", func(t *testing.T) {
		srv, got := captureRequest(t)
		yamlInput := "text: from yaml\njson:\n  score: 42\n  nested:\n    ok: true\n"
		inputFile := writeTempEvalFile(t, "input.yaml", yamlInput)

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", envFile, "--input", inputFile, "--json"}, "")
		require.NoError(t, err)

		require.NotNil(t, got.Input)
		require.NotNil(t, got.Input.Text)
		assert.Equal(t, "from yaml", *got.Input.Text)
		assert.JSONEq(t, `{"score":42,"nested":{"ok":true}}`, string(got.Input.JSON))
	})

	t.Run("yaml_stdin_converted_to_json", func(t *testing.T) {
		srv, got := captureRequest(t)
		yamlInput := "text: from yaml stdin\njson:\n  flag: true\n"

		_, _, err := runSystemOneEvaluateForTest(t, context.Background(), srv.URL, "proj-1",
			[]string{"--spec", envFile, "--input", "-", "--json"}, yamlInput)
		require.NoError(t, err)

		require.NotNil(t, got.Input)
		require.NotNil(t, got.Input.Text)
		assert.Equal(t, "from yaml stdin", *got.Input.Text)
		assert.JSONEq(t, `{"flag":true}`, string(got.Input.JSON))
	})
}

func TestSystemOneEvaluateCLI_CancellationNoRetry(t *testing.T) {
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

	specFile := writeTempEvalFile(t, "rule.json", testEvalEnvelopeJSON)
	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		_, _, callErr := runSystemOneEvaluateForTest(t, ctx, srv.URL, "proj-1",
			[]string{"--spec", specFile, "--text", "hello"}, "",
			hubclient.WithRetry(3, time.Millisecond))
		errCh <- callErr
	}()

	<-started
	cancel()

	err := <-errCh
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, exitCodeFor(err))
	assert.Equal(t, int32(1), calls.Load(), "cancelled CLI call must abort with zero retries")
}

func TestSystemOneEvaluateCLI_AgentModeAndWindowsGate(t *testing.T) {
	// Agent mode allowlist: system-one, system-one.evaluate, and system-one.instances allowed (D7(a)).
	assert.True(t, agentAllowed["system-one"], "system-one must be allowed in agent mode (D7(a))")
	assert.True(t, agentAllowed["system-one.evaluate"], "system-one.evaluate must be allowed in agent mode (D7(a))")
	assert.True(t, agentAllowed["system-one.instances"], "system-one.instances must be allowed in agent mode (D7(a))")

	// Verify command tree survives applyModeRestrictions(ModeAgent).
	agentRoot, _ := gateTestTree(t)
	applyModeRestrictions(agentRoot, ModeAgent)
	found, _, err := agentRoot.Find([]string{"system-one", "evaluate"})
	require.NoError(t, err)
	assert.Equal(t, "evaluate", found.Name())

	// Windows gate allowlist: system-one, system-one.evaluate, and system-one.instances allowed.
	assert.True(t, windowsAllowed["system-one"], "system-one must be allowed on Windows")
	assert.True(t, windowsAllowed["system-one.evaluate"], "system-one.evaluate must be allowed on Windows")
	assert.True(t, windowsAllowed["system-one.instances"], "system-one.instances must be allowed on Windows")

	winRoot, _ := gateTestTree(t)
	applyPlatformRestrictions(winRoot, "windows")
	winFound, _, err := winRoot.Find([]string{"system-one", "evaluate"})
	require.NoError(t, err)
	assert.Nil(t, windowsRefusal(winFound), "system-one evaluate must not be gated on Windows")
}

// TestSystemOneEvaluateTypesMatchHub pins JSON field parity between the server
// v1 request/response structs in pkg/hub and the client mirror types in
// pkg/hubclient.
func TestSystemOneEvaluateTypesMatchHub(t *testing.T) {
	assert.Equal(t, hub.SystemOneEvaluateVersion, hubclient.SystemOneEvaluateVersion)

	checkParity := func(t *testing.T, name string, hubType, clientType reflect.Type) {
		t.Helper()
		hubPaths := map[string]bool{}
		jsonFieldPaths(hubType, "", hubPaths)
		clientPaths := map[string]bool{}
		jsonFieldPaths(clientType, "", clientPaths)

		var missing, extra []string
		for p := range hubPaths {
			if !clientPaths[p] {
				missing = append(missing, p)
			}
		}
		for p := range clientPaths {
			if !hubPaths[p] {
				extra = append(extra, p)
			}
		}
		sort.Strings(missing)
		sort.Strings(extra)
		assert.Empty(t, missing, "%s: hub fields not mirrored in hubclient", name)
		assert.Empty(t, extra, "%s: hubclient fields not present in hub", name)
		assert.NotEmpty(t, hubPaths, "%s: expected non-empty field set", name)
	}

	checkParity(t, "SystemOneEvaluateRequest",
		reflect.TypeOf(hub.SystemOneEvaluateRequest{}),
		reflect.TypeOf(hubclient.SystemOneEvaluateRequest{}),
	)
	checkParity(t, "SystemOneEvaluateResponse",
		reflect.TypeOf(hub.SystemOneEvaluateResponse{}),
		reflect.TypeOf(hubclient.SystemOneEvaluateResponse{}),
	)
}

func TestSystemOneHelp_PointsToSkillAndBounded(t *testing.T) {
	t.Cleanup(func() {
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
		for _, c := range []*cobra.Command{rootCmd, systemOneCmd, systemOneEvaluateCmd} {
			if f := c.Flags().Lookup("help"); f != nil {
				_ = f.Value.Set("false")
				f.Changed = false
			}
		}
	})

	var parentOut bytes.Buffer
	rootCmd.SetOut(&parentOut)
	rootCmd.SetErr(&parentOut)
	rootCmd.SetArgs([]string{"system-one", "--help"})
	require.NoError(t, rootCmd.Execute())
	assert.Contains(t, parentOut.String(), "scion-system-one")

	var evalOut bytes.Buffer
	rootCmd.SetOut(&evalOut)
	rootCmd.SetErr(&evalOut)
	rootCmd.SetArgs([]string{"system-one", "evaluate", "--help"})
	require.NoError(t, rootCmd.Execute())
	helpText := evalOut.String()
	assert.Contains(t, helpText, "scion-system-one")
	assert.Contains(t, helpText, "scion help global-flags")
	assert.Contains(t, helpText, "send {} and read the validator path")
	const embeddedSpec = `{"version":1,"questions":[{"id":"ok","type":"binary","instructions":"Is this ready?"}],"output":{"question":"ok"}}`
	assert.Contains(t, helpText, embeddedSpec)
	assert.True(t, json.Valid([]byte(embeddedSpec)), "embedded help spec must be valid JSON")
	evalEnv := spec.EvaluateContentEnv()
	_, compileErr := spec.Compile([]byte(embeddedSpec), spec.CompileOptions{
		Kind:        spec.KindJudgmentBool,
		Environment: &evalEnv,
		Inputs:      []string{spec.EvaluateFieldText},
	})
	require.NoError(t, compileErr, "embedded help spec must compile against evaluate@v1")
	lines := strings.Count(helpText, "\n")
	assert.Less(t, lines, 60, "scion system-one evaluate --help must stay under 60 lines (got %d)", lines)
	t.Logf("scion system-one evaluate --help line count: %d", lines)
}
