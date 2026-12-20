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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerCreate_ChatSourceFlags(t *testing.T) {
	origName := triggerName
	origWebhook := triggerWebhookRef
	origGitHub := triggerGitHubSource
	origChat := triggerChatRef
	origIncAgent := triggerIncludeAgentMsgs
	origTypes := triggerMatchTypes
	origWhere := triggerWhereRules
	origSubject := triggerSubjectExpr
	origOnSubject := triggerOnSubject
	origAgent := triggerAgent
	origMsg := triggerMessage
	defer func() {
		triggerName = origName
		triggerWebhookRef = origWebhook
		triggerGitHubSource = origGitHub
		triggerChatRef = origChat
		triggerIncludeAgentMsgs = origIncAgent
		triggerMatchTypes = origTypes
		triggerWhereRules = origWhere
		triggerSubjectExpr = origSubject
		triggerOnSubject = origOnSubject
		triggerAgent = origAgent
		triggerMessage = origMsg
	}()

	triggerName = "chat-ops"
	triggerWebhookRef = ""
	triggerGitHubSource = false
	triggerChatRef = "conv:11111111-1111-1111-1111-111111111111"
	triggerIncludeAgentMsgs = true
	triggerMatchTypes = nil
	triggerWhereRules = []string{`event.message.body.matches("(?i)deploy")`}
	triggerSubjectExpr = "event.subject"
	triggerOnSubject = "reuse"
	triggerAgent = "lead"
	triggerMessage = "check chat message"

	req, err := buildCreateTriggerRequest()
	require.NoError(t, err)
	assert.Equal(t, "chat", req.Source.Kind)
	assert.Equal(t, "11111111-1111-1111-1111-111111111111", req.Source.ID)
	assert.True(t, req.IncludeAgentMessages)
	require.NotNil(t, req.Match)
	assert.Equal(t, []string{"chat.message.text"}, req.Match.Types, "--chat defaults match.types to chat.message.text when --type is omitted")
	require.Len(t, req.Match.Rules, 1)
	assert.Equal(t, "cel", req.Match.Rules[0].Dialect)
	assert.Equal(t, `event.message.body.matches("(?i)deploy")`, req.Match.Rules[0].Expr)
	require.NotNil(t, req.Subject)
	assert.Equal(t, "event.subject", req.Subject.Expr)
	assert.Equal(t, "reuse", req.Subject.Mode)

	// Mutually exclusive check.
	triggerGitHubSource = true
	_, err = buildCreateTriggerRequest()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

func TestTriggerChatCommands_StructureAndArgs(t *testing.T) {
	chatCmd, _, err := triggerCmd.Find([]string{"chat"})
	require.NoError(t, err)
	require.Equal(t, "chat", chatCmd.Name())

	for _, sub := range []string{"enable", "disable", "status"} {
		found, _, err := chatCmd.Find([]string{sub})
		require.NoError(t, err, "subcommand %s must exist under trigger chat", sub)
		assert.Equal(t, sub, found.Name())
	}
	for _, removed := range []string{"bind", "unbind", "bindings"} {
		found, _, err := chatCmd.Find([]string{removed})
		if err == nil {
			assert.NotEqual(t, removed, found.Name(), "retired subcommand %s must not exist", removed)
		}
	}
}

func TestTriggerChatCommands_ModesAndWindowsGate(t *testing.T) {
	allPaths := []string{
		"trigger.chat",
		"trigger.chat.enable",
		"trigger.chat.disable",
		"trigger.chat.status",
	}
	agentAllowedPaths := map[string]bool{
		"trigger.chat":        true,
		"trigger.chat.status": true,
	}

	for _, path := range allPaths {
		assert.True(t, windowsAllowed[path], "%s must be in windowsAllowed", path)
		assert.Equal(t, agentAllowedPaths[path], agentAllowed[path], "agentAllowed[%q]", path)
		assert.NotNil(t, resolveCommandPath(rootCmd, path), "rootCmd must contain %q", path)
	}

	realTrigger := resolveCommandPath(rootCmd, "trigger")
	require.NotNil(t, realTrigger)

	// Human mode exposes enable, disable, and status.
	humanRoot := &cobra.Command{Use: "scion"}
	humanRoot.AddCommand(cloneCommandShape(realTrigger))
	applyModeRestrictions(humanRoot, ModeHuman)
	humanRemaining := collectCommandNames(humanRoot)
	for _, path := range allPaths {
		assert.Contains(t, humanRemaining, path, "human mode must include %s", path)
	}

	// Agent mode retains trigger.chat and trigger.chat.status, stripping enable/disable.
	agentRoot := &cobra.Command{Use: "scion"}
	agentRoot.AddCommand(cloneCommandShape(realTrigger))
	applyModeRestrictions(agentRoot, ModeAgent)
	agentRemaining := collectCommandNames(agentRoot)
	for _, path := range allPaths {
		if agentAllowedPaths[path] {
			assert.Contains(t, agentRemaining, path, "agent mode must include %s", path)
			assert.NotNil(t, resolveCommandPath(agentRoot, path), "agent mode tree must resolve %s", path)
		} else {
			assert.NotContains(t, agentRemaining, path, "agent mode must exclude %s", path)
			assert.Nil(t, resolveCommandPath(agentRoot, path), "agent mode tree must not resolve %s", path)
		}
	}
	found, rem, err := agentRoot.Find([]string{"trigger", "chat", "status"})
	require.NoError(t, err)
	assert.Equal(t, "status", found.Name(), "trigger chat status must resolve in agent mode")
	assert.Empty(t, rem)
	for _, gated := range []string{"enable", "disable"} {
		found, rem, err = agentRoot.Find([]string{"trigger", "chat", gated})
		require.NoError(t, err)
		assert.Equal(t, "chat", found.Name(), "trigger chat %s must not match a subcommand in agent mode", gated)
		assert.Equal(t, []string{gated}, rem)
	}
}

func TestTriggerChatEnable_WarningCopyAndHelpInvariants(t *testing.T) {
	for name, sentence := range map[string]string{
		"group":  chatEnableGroupWarning,
		"direct": chatEnableDirectWarning,
	} {
		// Exactly one sentence: ends with '.', and contains no interior ". " sentence break.
		assert.True(t, strings.HasSuffix(sentence, "."), "%s warning must end with a period", name)
		assert.NotContains(t, strings.TrimSuffix(sentence, "."), ". ", "%s warning must be exactly one sentence", name)
		assert.Contains(t, sentence, "readable by project members holding trigger.read", "%s warning must state trigger.read visibility", name)
		assert.NotContains(t, sentence, "hub.chat_triggers", "%s warning must not name experiments", name)
		assert.NotContains(t, sentence, "hub.triggers", "%s warning must not name experiments", name)
	}
	assert.Contains(t, chatEnableGroupWarning, "all group conversations in the project")
	assert.Contains(t, chatEnableDirectWarning, "direct messages")

	// Help text includes both one-sentence warnings and N4 classifier cost note, with no experiment names.
	assert.Contains(t, triggerChatEnableCmd.Long, chatEnableGroupWarning)
	assert.Contains(t, triggerChatEnableCmd.Long, chatEnableDirectWarning)
	assert.Contains(t, triggerChatEnableCmd.Long, "Classifier cost note")
	assert.NotContains(t, triggerChatEnableCmd.Long, "hub.chat_triggers")
	assert.NotContains(t, triggerChatEnableCmd.Long, "hub.triggers")
}

func withChatSourcesFakeHub(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	client, err := hubclient.New(ts.URL)
	require.NoError(t, err)

	origFn := triggerHubContextFn
	t.Cleanup(func() { triggerHubContextFn = origFn })
	triggerHubContextFn = func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		return &HubContext{Client: client}, "proj-1", ctx, cancel, nil
	}
}

func captureStdoutForTriggerChatTest(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	runErr := fn()
	_ = w.Close()
	os.Stdout = origStdout
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), runErr
}

func TestTriggerChatEnableDisable_FlagCombinationsAndRMW(t *testing.T) {
	origEG, origED := triggerChatEnableGroup, triggerChatEnableDirect
	origDG, origDD := triggerChatDisableGroup, triggerChatDisableDirect
	origFmt := outputFormat
	defer func() {
		triggerChatEnableGroup, triggerChatEnableDirect = origEG, origED
		triggerChatDisableGroup, triggerChatDisableDirect = origDG, origDD
		outputFormat = origFmt
		triggerChatEnableCmd.SetOut(nil)
		triggerChatDisableCmd.SetOut(nil)
	}()
	outputFormat = ""

	type state struct {
		group  bool
		direct bool
	}

	t.Run("enable no flags sets both group and direct and prints both warnings", func(t *testing.T) {
		st := state{group: false, direct: false}
		var methods []string
		var putReq hubclient.PutChatTriggerSourcesRequest
		withChatSourcesFakeHub(t, func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			case http.MethodPut:
				require.NoError(t, json.NewDecoder(r.Body).Decode(&putReq))
				st.group, st.direct = putReq.Group, putReq.Direct
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			}
		})

		triggerChatEnableGroup, triggerChatEnableDirect = false, false
		var buf bytes.Buffer
		triggerChatEnableCmd.SetOut(&buf)
		require.NoError(t, runTriggerChatEnable(triggerChatEnableCmd, nil))

		assert.Equal(t, []string{http.MethodGet, http.MethodPut}, methods)
		assert.True(t, putReq.Group)
		assert.True(t, putReq.Direct)
		assert.Contains(t, buf.String(), chatEnableGroupWarning)
		assert.Contains(t, buf.String(), chatEnableDirectWarning)
		assert.Contains(t, buf.String(), "group=true direct=true")
	})

	t.Run("enable --group preserves existing direct=true via RMW", func(t *testing.T) {
		st := state{group: false, direct: true}
		var putReq hubclient.PutChatTriggerSourcesRequest
		withChatSourcesFakeHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			case http.MethodPut:
				require.NoError(t, json.NewDecoder(r.Body).Decode(&putReq))
				st.group, st.direct = putReq.Group, putReq.Direct
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			}
		})

		triggerChatEnableGroup, triggerChatEnableDirect = true, false
		var buf bytes.Buffer
		triggerChatEnableCmd.SetOut(&buf)
		require.NoError(t, runTriggerChatEnable(triggerChatEnableCmd, nil))

		assert.True(t, putReq.Group)
		assert.True(t, putReq.Direct, "RMW must preserve direct=true")
		assert.Contains(t, buf.String(), chatEnableGroupWarning)
		assert.NotContains(t, buf.String(), chatEnableDirectWarning)
	})

	t.Run("enable --direct preserves existing group=true via RMW", func(t *testing.T) {
		st := state{group: true, direct: false}
		var putReq hubclient.PutChatTriggerSourcesRequest
		withChatSourcesFakeHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			case http.MethodPut:
				require.NoError(t, json.NewDecoder(r.Body).Decode(&putReq))
				st.group, st.direct = putReq.Group, putReq.Direct
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			}
		})

		triggerChatEnableGroup, triggerChatEnableDirect = false, true
		var buf bytes.Buffer
		triggerChatEnableCmd.SetOut(&buf)
		require.NoError(t, runTriggerChatEnable(triggerChatEnableCmd, nil))

		assert.True(t, putReq.Group, "RMW must preserve group=true")
		assert.True(t, putReq.Direct)
		assert.NotContains(t, buf.String(), chatEnableGroupWarning)
		assert.Contains(t, buf.String(), chatEnableDirectWarning)
	})

	t.Run("disable --direct preserves group=true via PUT and notes direct purge", func(t *testing.T) {
		st := state{group: true, direct: true}
		var methods []string
		var putReq hubclient.PutChatTriggerSourcesRequest
		withChatSourcesFakeHub(t, func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			case http.MethodPut:
				require.NoError(t, json.NewDecoder(r.Body).Decode(&putReq))
				st.group, st.direct = putReq.Group, putReq.Direct
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			}
		})

		triggerChatDisableGroup, triggerChatDisableDirect = false, true
		var buf bytes.Buffer
		triggerChatDisableCmd.SetOut(&buf)
		require.NoError(t, runTriggerChatDisable(triggerChatDisableCmd, nil))

		assert.Equal(t, []string{http.MethodGet, http.MethodPut}, methods)
		assert.True(t, putReq.Group, "disable --direct must preserve group=true")
		assert.False(t, putReq.Direct)
		assert.Contains(t, buf.String(), "group=true direct=false")
		assert.Contains(t, buf.String(), "purged")
	})

	t.Run("disable --group preserves direct=true via PUT and does not claim direct purge", func(t *testing.T) {
		st := state{group: true, direct: true}
		var methods []string
		var putReq hubclient.PutChatTriggerSourcesRequest
		withChatSourcesFakeHub(t, func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			case http.MethodPut:
				require.NoError(t, json.NewDecoder(r.Body).Decode(&putReq))
				st.group, st.direct = putReq.Group, putReq.Direct
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: st.group, Direct: st.direct})
			}
		})

		triggerChatDisableGroup, triggerChatDisableDirect = true, false
		var buf bytes.Buffer
		triggerChatDisableCmd.SetOut(&buf)
		require.NoError(t, runTriggerChatDisable(triggerChatDisableCmd, nil))

		assert.Equal(t, []string{http.MethodGet, http.MethodPut}, methods)
		assert.False(t, putReq.Group)
		assert.True(t, putReq.Direct, "disable --group must preserve direct=true")
		assert.NotContains(t, buf.String(), "purged")
	})

	t.Run("disable no flags calls DELETE when both end up false", func(t *testing.T) {
		var methods []string
		withChatSourcesFakeHub(t, func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: true, Direct: true})
			case http.MethodDelete:
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: false, Direct: false})
			}
		})

		triggerChatDisableGroup, triggerChatDisableDirect = false, false
		var buf bytes.Buffer
		triggerChatDisableCmd.SetOut(&buf)
		require.NoError(t, runTriggerChatDisable(triggerChatDisableCmd, nil))

		assert.Equal(t, []string{http.MethodGet, http.MethodDelete}, methods)
		assert.Contains(t, buf.String(), "group=false direct=false")
		assert.Contains(t, buf.String(), "purged")
	})

	t.Run("enable --direct surfaces 400 experiment-off error verbatim", func(t *testing.T) {
		const serverMsg = "Direct chat triggers require the hub.chat_triggers_direct experiment to be enabled"
		withChatSourcesFakeHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{Group: false, Direct: false})
			case http.MethodPut:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "validation_error",
						"message": serverMsg,
					},
				})
			}
		})

		triggerChatEnableGroup, triggerChatEnableDirect = false, true
		err := runTriggerChatEnable(triggerChatEnableCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), serverMsg)
	})
}

func TestTriggerChatStatus_TableAndJSON(t *testing.T) {
	origFmt := outputFormat
	defer func() {
		outputFormat = origFmt
		triggerChatStatusCmd.SetOut(nil)
	}()

	ts := time.Date(2026, 12, 20, 2, 15, 0, 0, time.UTC)
	withChatSourcesFakeHub(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/api/v1/projects/proj-1/trigger-sources/chat", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.ChatTriggerSources{
			Group:     true,
			Direct:    false,
			UpdatedBy: "11111111-1111-1111-1111-111111111111",
			UpdatedAt: &ts,
		})
	})

	t.Run("table output", func(t *testing.T) {
		outputFormat = ""
		var buf bytes.Buffer
		triggerChatStatusCmd.SetOut(&buf)
		require.NoError(t, runTriggerChatStatus(triggerChatStatusCmd, nil))
		out := buf.String()
		assert.Contains(t, out, "GROUP")
		assert.Contains(t, out, "DIRECT")
		assert.Contains(t, out, "UPDATED BY")
		assert.Contains(t, out, "UPDATED AT")
		assert.Contains(t, out, "true")
		assert.Contains(t, out, "false")
		assert.Contains(t, out, "11111111-1111-1111-1111-111111111111")
	})

	t.Run("json output", func(t *testing.T) {
		outputFormat = "json"
		out, err := captureStdoutForTriggerChatTest(t, func() error {
			return runTriggerChatStatus(triggerChatStatusCmd, nil)
		})
		require.NoError(t, err)
		var decoded hubclient.ChatTriggerSources
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		assert.True(t, decoded.Group)
		assert.False(t, decoded.Direct)
		assert.Equal(t, "11111111-1111-1111-1111-111111111111", decoded.UpdatedBy)
		require.NotNil(t, decoded.UpdatedAt)
		assert.True(t, decoded.UpdatedAt.Equal(ts))
	})
}

func TestTriggerCreate_ChatFlagValueOracle(t *testing.T) {
	flag := triggerCreateCmd.Flags().Lookup("chat")
	require.NotNil(t, flag, "--chat flag must exist on trigger create")
	assert.Equal(t, "string", flag.Value.Type(), "--chat must accept <conversation> value")
}

func TestTriggerList_SourceChatHelpOracle(t *testing.T) {
	flag := triggerListCmd.Flags().Lookup("source")
	require.NotNil(t, flag, "--source flag must exist on trigger list")
	assert.Contains(t, flag.Usage, "chat", "trigger list --source help must document chat")
}
