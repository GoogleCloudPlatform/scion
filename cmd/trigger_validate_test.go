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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerValidateCmd_ValidAndInvalidRule(t *testing.T) {
	const projectID = "11111111-1111-1111-1111-111111111111"

	var (
		gotReq       hubclient.ValidateTriggerMatchRequest
		failNext     bool
		nextWarnings []hubclient.TriggerLintWarning
	)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/projects/"+projectID+"/triggers/validate", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		if failNext {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_rule","message":"invalid match rule [element 2] (input): field \"event.message.body\" is not declared in content environment \"trigger\"","details":{"field":"match","elements":[{"element":2,"dialect":"system_one","category":"input","path":"inputs[0]","message":"field \"event.message.body\" is not declared in content environment \"trigger\"","line":1,"column":1}]}}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(hubclient.ValidateTriggerMatchResponse{
			Valid:     true,
			RuleCount: len(gotReq.Match.Rules),
			Warnings:  nextWarnings,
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

	t.Run("valid_text_and_json_exit_zero", func(t *testing.T) {
		failNext = false
		triggerValidateTypes = []string{"webhook.received"}
		triggerValidateWhere = []string{
			`event.type == "webhook.received"`,
			`system_one:{"inputs":["event.payload"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Urgent?"}],"output":{"question":"q1"}}}`,
		}
		triggerValidateWhereFile = ""
		triggerValidateSourceKind = "webhook"
		triggerValidateFormat = "text"

		var runErr error
		out := captureStdout(t, func() {
			runErr = runTriggerValidate(triggerValidateCmd, nil)
		})
		require.NoError(t, runErr)
		assert.Contains(t, out, "Match rules valid (2 rules).")
		assert.Equal(t, "webhook", gotReq.SourceKind)
		require.NotNil(t, gotReq.Match)
		require.Len(t, gotReq.Match.Rules, 2)
		assert.Equal(t, "cel", gotReq.Match.Rules[0].Dialect)
		assert.Equal(t, "system_one", gotReq.Match.Rules[1].Dialect)

		triggerValidateFormat = "json"
		outJSON := captureStdout(t, func() {
			runErr = runTriggerValidate(triggerValidateCmd, nil)
		})
		require.NoError(t, runErr)
		var decoded hubclient.ValidateTriggerMatchResponse
		require.NoError(t, json.Unmarshal([]byte(outJSON), &decoded))
		assert.True(t, decoded.Valid)
		assert.Equal(t, 2, decoded.RuleCount)
	})

	t.Run("invalid_rule_exits_nonzero_and_json_preserves_envelope", func(t *testing.T) {
		failNext = true
		triggerValidateTypes = []string{"webhook.received"}
		triggerValidateWhere = []string{
			`event.type == "webhook.received"`,
			`system_one:{"inputs":["event.message.body"]}`,
		}
		triggerValidateWhereFile = ""
		triggerValidateSourceKind = "webhook"
		triggerValidateFormat = "text"

		err := runTriggerValidate(triggerValidateCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "event.message.body")

		triggerValidateFormat = "json"
		var runErr error
		outJSON := captureStdout(t, func() {
			runErr = runTriggerValidate(triggerValidateCmd, nil)
		})
		require.Error(t, runErr)
		var env map[string]any
		require.NoError(t, json.Unmarshal([]byte(outJSON), &env))
		errObj, ok := env["error"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "invalid_rule", errObj["code"])
		details, ok := errObj["details"].(map[string]any)
		require.True(t, ok)
		elems, ok := details["elements"].([]any)
		require.True(t, ok)
		require.Len(t, elems, 1)
	})

	t.Run("where_file_and_conflict", func(t *testing.T) {
		failNext = false
		tmp := filepath.Join(t.TempDir(), "rules.json")
		require.NoError(t, os.WriteFile(tmp, []byte(`[{"dialect":"cel","expr":"true"}]`), 0o600))

		triggerValidateWhere = []string{"true"}
		triggerValidateWhereFile = tmp
		triggerValidateFormat = "text"
		err := runTriggerValidate(triggerValidateCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--where and --where-file cannot be used together")

		triggerValidateWhere = nil
		triggerValidateWhereFile = tmp
		var runErr error
		_ = captureStdout(t, func() {
			runErr = runTriggerValidate(triggerValidateCmd, nil)
		})
		require.NoError(t, runErr)
		require.Len(t, gotReq.Match.Rules, 1)
		assert.Equal(t, "true", gotReq.Match.Rules[0].Expr)
	})

	t.Run("warnings_printed_to_stderr_and_preserved_in_json", func(t *testing.T) {
		failNext = false
		nextWarnings = []hubclient.TriggerLintWarning{{
			Slot:    "match",
			Code:    "optional_event_unsubscribed",
			Message: `GitHub App is not subscribed to optional webhook event "push"`,
		}}
		t.Cleanup(func() { nextWarnings = nil })

		triggerValidateTypes = []string{"github.push"}
		triggerValidateWhere = nil
		triggerValidateWhereFile = ""
		triggerValidateSourceKind = "github"
		triggerValidateFormat = "text"

		var runErr error
		var stdout, stderr string
		stderr = captureStderr(t, func() {
			stdout = captureStdout(t, func() {
				runErr = runTriggerValidate(triggerValidateCmd, nil)
			})
		})
		require.NoError(t, runErr)
		assert.Contains(t, stdout, "Match rules valid (0 rules).")
		assert.NotContains(t, stdout, "Warning:")
		assert.Contains(t, stderr, `Warning: GitHub App is not subscribed to optional webhook event "push"`)

		triggerValidateFormat = "json"
		var jsonOut, jsonErr string
		jsonErr = captureStderr(t, func() {
			jsonOut = captureStdout(t, func() {
				runErr = runTriggerValidate(triggerValidateCmd, nil)
			})
		})
		require.NoError(t, runErr)
		assert.Empty(t, jsonErr)
		var decoded hubclient.ValidateTriggerMatchResponse
		require.NoError(t, json.Unmarshal([]byte(jsonOut), &decoded))
		assert.True(t, decoded.Valid)
		require.Len(t, decoded.Warnings, 1)
		assert.Equal(t, "optional_event_unsubscribed", decoded.Warnings[0].Code)
	})
}

func TestTriggerValidateCmd_AgentAndWindowsAllowed(t *testing.T) {
	assert.True(t, agentAllowed["trigger.validate"], "trigger.validate must be allowed in agent mode")
	assert.True(t, windowsAllowed["trigger.validate"], "trigger.validate must be allowed on Windows")
}

func TestTriggerValidateCmd_TypeFlagHelp(t *testing.T) {
	f := triggerValidateCmd.Flags().Lookup("type")
	require.NotNil(t, f, "--type flag must exist on trigger validate")
	assert.Contains(t, f.Usage, "webhook.received for webhook")
	assert.Contains(t, f.Usage, "chat.message.text for chat")
}
