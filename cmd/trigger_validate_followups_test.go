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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerValidateCmd_JSONErrorSuppressesStderrBanner(t *testing.T) {
	const projectID = "22222222-2222-2222-2222-222222222222"

	var mode string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/projects/"+projectID+"/triggers/validate", func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "json_error":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_rule","message":"invalid match rule [element 1] (input): undeclared field","details":{"field":"match"}}}`))
		case "non_json_error":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream bad gateway"))
		default:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(hubclient.ValidateTriggerMatchResponse{Valid: true, RuleCount: 1})
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origFn := triggerHubContextFn
	t.Cleanup(func() { triggerHubContextFn = origFn })
	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return &HubContext{Client: client}, projectID, ctx, cancel, nil
	}

	origTypes := triggerValidateTypes
	origWhere := triggerValidateWhere
	origWhereFile := triggerValidateWhereFile
	origSourceKind := triggerValidateSourceKind
	origFormat := triggerValidateFormat
	t.Cleanup(func() {
		triggerValidateTypes = origTypes
		triggerValidateWhere = origWhere
		triggerValidateWhereFile = origWhereFile
		triggerValidateSourceKind = origSourceKind
		triggerValidateFormat = origFormat
	})

	triggerValidateTypes = []string{"webhook.received"}
	triggerValidateWhere = []string{`system_one:{"inputs":["event.message.body"]}`}
	triggerValidateWhereFile = ""
	triggerValidateSourceKind = "webhook"

	t.Run("json_mode_returns_jsonReportedError", func(t *testing.T) {
		mode = "json_error"
		triggerValidateFormat = "json"

		var runErr error
		out := captureStdout(t, func() {
			runErr = runTriggerValidate(triggerValidateCmd, nil)
		})
		require.Error(t, runErr)
		assert.True(t, isReportedInJSON(runErr), "JSON mode must return jsonReportedError to suppress duplicate stderr banner")

		var env map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &env))
		errObj, ok := env["error"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "invalid_rule", errObj["code"])
	})

	t.Run("text_mode_does_not_suppress_stderr_banner", func(t *testing.T) {
		mode = "json_error"
		triggerValidateFormat = "text"

		runErr := runTriggerValidate(triggerValidateCmd, nil)
		require.Error(t, runErr)
		assert.False(t, isReportedInJSON(runErr), "text mode must print the error banner on stderr")
	})

	t.Run("json_mode_non_json_server_error_keeps_stderr_banner", func(t *testing.T) {
		mode = "non_json_error"
		triggerValidateFormat = "json"

		var runErr error
		out := captureStdout(t, func() {
			runErr = runTriggerValidate(triggerValidateCmd, nil)
		})
		require.Error(t, runErr)
		assert.Empty(t, out)
		assert.False(t, isReportedInJSON(runErr), "non-JSON errors were not written to stdout and must not be suppressed")
	})
}

func TestTriggerValidateCmd_RuleCountPluralization(t *testing.T) {
	const projectID = "33333333-3333-3333-3333-333333333333"

	var ruleCount int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/projects/"+projectID+"/triggers/validate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.ValidateTriggerMatchResponse{
			Valid:     true,
			RuleCount: ruleCount,
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origFn := triggerHubContextFn
	t.Cleanup(func() { triggerHubContextFn = origFn })
	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return &HubContext{Client: client}, projectID, ctx, cancel, nil
	}

	origTypes := triggerValidateTypes
	origWhere := triggerValidateWhere
	origWhereFile := triggerValidateWhereFile
	origSourceKind := triggerValidateSourceKind
	origFormat := triggerValidateFormat
	t.Cleanup(func() {
		triggerValidateTypes = origTypes
		triggerValidateWhere = origWhere
		triggerValidateWhereFile = origWhereFile
		triggerValidateSourceKind = origSourceKind
		triggerValidateFormat = origFormat
	})

	triggerValidateTypes = nil
	triggerValidateWhere = nil
	triggerValidateWhereFile = ""
	triggerValidateSourceKind = ""
	triggerValidateFormat = "text"

	cases := []struct {
		count int
		want  string
	}{
		{count: 0, want: "Match rules valid (0 rules).\n"},
		{count: 1, want: "Match rules valid (1 rule).\n"},
		{count: 2, want: "Match rules valid (2 rules).\n"},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("count_%d", tc.count), func(t *testing.T) {
			ruleCount = tc.count
			var runErr error
			out := captureStdout(t, func() {
				runErr = runTriggerValidate(triggerValidateCmd, nil)
			})
			require.NoError(t, runErr)
			assert.Equal(t, tc.want, out)
		})
	}
}
