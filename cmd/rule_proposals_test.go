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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func installRuleProposalsTestHub(t *testing.T, handler http.HandlerFunc, credKind hubsync.CredentialKind) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	origProp := ruleProposalsHubContextFn
	origTrig := triggerHubContextFn
	hubFn := func() (*HubContext, string, context.Context, context.CancelFunc, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		return &HubContext{
			Client:         c,
			Endpoint:       srv.URL,
			CredentialKind: credKind,
		}, "proj-1", ctx, cancel, nil
	}
	ruleProposalsHubContextFn = hubFn
	triggerHubContextFn = hubFn
	t.Cleanup(func() {
		ruleProposalsHubContextFn = origProp
		triggerHubContextFn = origTrig
		outputJSONFlag = false
		outputFormat = ""
	})
}

func TestRuleProposalsCLI_ListTableAndJSON(t *testing.T) {
	now := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
	expires := now.Add(72 * time.Hour)
	targetID := "11111111-2222-3333-4444-555555555555"
	baseRev := int64(4)

	var seenQuery string
	installRuleProposalsTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hubclient.ListRuleProposalsResponse{
			Scope: "caller",
			Proposals: []hubclient.RuleProposalView{
				{
					ID:              "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
					ProjectID:       "proj-1",
					Consumer:        "trigger",
					TargetID:        &targetID,
					BaseRevision:    &baseRev,
					Verb:            "update",
					ContentDigest:   "0123456789abcdef0123456789abcdef",
					ProposerLabel:   "worker-alpha",
					Status:          "pending",
					CreatedAt:       now,
					ExpiresAt:       expires,
					Diff:            &hubclient.RuleProposalDiffView{TargetName: "deploy-hook"},
					ProposerDeleted: false,
				},
				{
					ID:              "ffffffff-1111-2222-3333-444444444444",
					ProjectID:       "proj-1",
					Consumer:        "trigger",
					Verb:            "create",
					ContentDigest:   "fedcba9876543210fedcba9876543210",
					ProposerLabel:   "proposer deleted",
					ProposerDeleted: true,
					Status:          "pending",
					CreatedAt:       now,
					ExpiresAt:       expires,
				},
			},
			NextCursor: "next-cur-1",
			TotalCount: 2,
			ServerTime: now,
		})
	}, hubsync.CredentialKindAgentToken)

	t.Run("table output", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		cmd := newRuleProposalsListCmd()
		require.NoError(t, cmd.Flags().Set("mine", "true"))
		require.NoError(t, cmd.Flags().Set("target", targetID))

		out := captureStdout(t, func() {
			require.NoError(t, runRuleProposalsList(cmd, nil))
		})
		assert.Contains(t, seenQuery, "status=pending")
		assert.Contains(t, seenQuery, "targetId="+targetID)
		assert.Contains(t, out, "Note: showing only rule proposals submitted by this agent.")
		assert.Contains(t, out, "ID")
		assert.Contains(t, out, "PROPOSER")
		assert.Contains(t, out, "BASE REV")
		assert.Contains(t, out, "DIGEST")
		assert.Contains(t, out, "aaaaaaaa")
		assert.Contains(t, out, "11111111 (deploy-hook)")
		assert.Contains(t, out, "worker-alpha")
		assert.Contains(t, out, "proposer deleted")
		assert.Contains(t, out, "0123456789ab")
		assert.Contains(t, out, "Next cursor: next-cur-1")
	})

	t.Run("json output with status all", func(t *testing.T) {
		origJSON := outputJSONFlag
		outputJSONFlag = true
		t.Cleanup(func() { outputJSONFlag = origJSON })

		cmd := newRuleProposalsListCmd()
		require.NoError(t, cmd.Flags().Set("status", "all"))

		out := captureStdout(t, func() {
			require.NoError(t, runRuleProposalsList(cmd, nil))
		})
		assert.NotContains(t, seenQuery, "status=")
		var decoded hubclient.ListRuleProposalsResponse
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		assert.Len(t, decoded.Proposals, 2)
		assert.Equal(t, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", decoded.Proposals[0].ID)
	})

	t.Run("mine rejected in human mode", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "human")
		cmd := newRuleProposalsListCmd()
		require.NoError(t, cmd.Flags().Set("mine", "true"))
		err := runRuleProposalsList(cmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--mine is only available in agent mode")
	})
}

func TestRuleProposalsCLI_Show(t *testing.T) {
	now := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
	targetID := "trg-1111"
	baseRev := int64(2)
	decRef := "dec-row-42"

	installRuleProposalsTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"proposal": hubclient.RuleProposalView{
				ID:                    "prop-9999",
				ProjectID:             "proj-1",
				Consumer:              "trigger",
				TargetID:              &targetID,
				BaseRevision:          &baseRev,
				BaseTargetDigest:      "basetargetdigest999",
				Verb:                  "update",
				Content:               "{\"payload\":{\"commandRedacted\":true,\"argc\":3,\"name\":\"safe\x1b[31m\"}}",
				ContentDigest:         "abcdef0123456789abcdef0123456789",
				ProposerPrincipalKind: "agent",
				ProposerPrincipalID:   "agent-9",
				ProposerLabel:         "worker-9",
				Status:                "pending",
				DecisionRef:           &decRef,
				CreatedAt:             now,
				ExpiresAt:             now.Add(24 * time.Hour),
				Summary:               "Update trigger deploy-hook",
				GovernsProposer:       true,
				GovernsProposerReason: "trigger targets proposing agent",
				Diff: &hubclient.RuleProposalDiffView{
					TargetName: "deploy-hook",
					Before:     map[string]any{"status": "active"},
					After:      map[string]any{"name": "updated"},
				},
			},
		})
	}, hubsync.CredentialKindOAuth)

	cmd := newRuleProposalsShowCmd()
	out := captureStdout(t, func() {
		require.NoError(t, runRuleProposalsShow(cmd, []string{"prop-9999"}))
	})

	assert.Contains(t, out, "Rule Proposal: prop-9999")
	assert.Contains(t, out, "Base Revision:  2")
	assert.Contains(t, out, "Content Digest: abcdef0123456789abcdef0123456789")
	assert.Contains(t, out, "Proposer:       worker-9 (agent:agent-9)")
	assert.Contains(t, out, "Decision Ref:   dec-row-42")
	assert.Contains(t, out, "Warning:        governs proposer (trigger targets proposing agent)")
	assert.Contains(t, out, "Content (redacted by Hub):")
	assert.Contains(t, out, "commandRedacted")
	assert.NotContains(t, out, "\x1b[31m", "ANSI escape must be escaped in terminal output")
}

func TestRuleProposalsCLI_Approve(t *testing.T) {
	const digest = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	baseRev := int64(5)
	var getCalls, approveCalls int
	var gotApproveBody hubclient.ApproveRuleProposalRequest

	installRuleProposalsTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/rule-proposals/prop-1":
			getCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"proposal": hubclient.RuleProposalView{
					ID:            "prop-1",
					ProjectID:     "proj-1",
					Consumer:      "trigger",
					Verb:          "update",
					BaseRevision:  &baseRev,
					ContentDigest: digest,
					Status:        "pending",
					ProposerLabel: "worker-1",
					Summary:       "Update trigger deploy-hook",
					Diff: &hubclient.RuleProposalDiffView{
						TargetName: "deploy-hook",
						Before:     map[string]any{"status": "active"},
						After:      map[string]any{"name": "deploy-hook-v2"},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/rule-proposals/prop-1/approve":
			approveCalls++
			_ = json.NewDecoder(r.Body).Decode(&gotApproveBody)
			_ = json.NewEncoder(w).Encode(hubclient.ApproveRuleProposalResponse{
				Proposal: hubclient.RuleProposalView{
					ID:            "prop-1",
					Verb:          "update",
					Status:        "approved",
					ContentDigest: digest,
				},
				Trigger: &hubclient.Trigger{ID: "trg-1", Name: "deploy", Status: "active"},
			})
		}
	}, hubsync.CredentialKindOAuth)

	t.Run("explicit digest skips GET", func(t *testing.T) {
		getCalls, approveCalls = 0, 0
		cmd := newRuleProposalsApproveCmd()
		require.NoError(t, cmd.Flags().Set("content-digest", digest))
		require.NoError(t, cmd.Flags().Set("base-revision", "5"))

		out := captureStdout(t, func() {
			require.NoError(t, runRuleProposalsApprove(cmd, []string{"prop-1"}))
		})
		assert.Equal(t, 0, getCalls)
		assert.Equal(t, 1, approveCalls)
		assert.Equal(t, digest, gotApproveBody.ContentDigest)
		require.NotNil(t, gotApproveBody.BaseRevision)
		assert.Equal(t, int64(5), *gotApproveBody.BaseRevision)
		assert.Contains(t, out, "Rule proposal approved: prop-1")
		assert.Contains(t, out, "Trigger: trg-1 (deploy, status=active)")
	})

	withTTY := func(t *testing.T, stdinTTY, stdoutTTY bool, input string) {
		t.Helper()
		origIn := ruleProposalApproveStdinIsTerminal
		origOut := ruleProposalApproveStdoutIsTerminal
		origStdin := ruleProposalApproveStdin
		ruleProposalApproveStdinIsTerminal = func() bool { return stdinTTY }
		ruleProposalApproveStdoutIsTerminal = func() bool { return stdoutTTY }
		ruleProposalApproveStdin = strings.NewReader(input)
		t.Cleanup(func() {
			ruleProposalApproveStdinIsTerminal = origIn
			ruleProposalApproveStdoutIsTerminal = origOut
			ruleProposalApproveStdin = origStdin
		})
	}

	t.Run("stdin not TTY and stdout TTY fails with zero calls", func(t *testing.T) {
		getCalls, approveCalls = 0, 0
		withTTY(t, false, true, "y\n")

		cmd := newRuleProposalsApproveCmd()
		err := runRuleProposalsApprove(cmd, []string{"prop-1"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--content-digest")
		assert.Contains(t, err.Error(), "scion rule proposals show prop-1")
		assert.Contains(t, err.Error(), "list --json")
		assert.Equal(t, 0, getCalls)
		assert.Equal(t, 0, approveCalls)
	})

	t.Run("stdin TTY and stdout not TTY fails with zero calls", func(t *testing.T) {
		getCalls, approveCalls = 0, 0
		withTTY(t, true, false, "y\n")

		cmd := newRuleProposalsApproveCmd()
		err := runRuleProposalsApprove(cmd, []string{"prop-1"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--content-digest")
		assert.Equal(t, 0, getCalls)
		assert.Equal(t, 0, approveCalls)
	})

	t.Run("json without digest fails even when both TTYs with zero calls", func(t *testing.T) {
		getCalls, approveCalls = 0, 0
		withTTY(t, true, true, "y\n")
		origJSON := outputJSONFlag
		outputJSONFlag = true
		t.Cleanup(func() { outputJSONFlag = origJSON })

		cmd := newRuleProposalsApproveCmd()
		err := runRuleProposalsApprove(cmd, []string{"prop-1"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--content-digest")
		assert.Equal(t, 0, getCalls)
		assert.Equal(t, 0, approveCalls)
	})

	t.Run("interactive confirm yes displays summary diff digest before prompt and approves", func(t *testing.T) {
		getCalls, approveCalls = 0, 0
		withTTY(t, true, true, "y\n")

		cmd := newRuleProposalsApproveCmd()
		out := captureStdout(t, func() {
			require.NoError(t, runRuleProposalsApprove(cmd, []string{"prop-1"}))
		})
		assert.Equal(t, 1, getCalls)
		assert.Equal(t, 1, approveCalls)
		assert.Equal(t, digest, gotApproveBody.ContentDigest)

		promptIdx := strings.Index(out, "Approve this rule proposal?")
		require.Greater(t, promptIdx, 0, "expected confirmation prompt in output")
		summaryIdx := strings.Index(out, "Update trigger deploy-hook")
		diffIdx := strings.Index(out, "deploy-hook-v2")
		digestIdx := strings.Index(out, digest)
		assert.Greater(t, summaryIdx, -1, "summary must be displayed")
		assert.Greater(t, diffIdx, -1, "diff must be displayed")
		assert.Greater(t, digestIdx, -1, "content digest must be displayed")
		assert.Less(t, summaryIdx, promptIdx, "summary must appear before confirmation prompt")
		assert.Less(t, diffIdx, promptIdx, "diff must appear before confirmation prompt")
		assert.Less(t, digestIdx, promptIdx, "content digest must appear before confirmation prompt")
		assert.Contains(t, out, "Rule proposal approved: prop-1")
	})

	t.Run("interactive confirm no cancels", func(t *testing.T) {
		getCalls, approveCalls = 0, 0
		withTTY(t, true, true, "n\n")

		cmd := newRuleProposalsApproveCmd()
		out := captureStdout(t, func() {
			require.NoError(t, runRuleProposalsApprove(cmd, []string{"prop-1"}))
		})
		assert.Equal(t, 1, getCalls)
		assert.Equal(t, 0, approveCalls)
		assert.Contains(t, out, "Approval cancelled.")
	})
}

func TestRuleProposalsCLI_RejectAndWithdraw(t *testing.T) {
	installRuleProposalsTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reject"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"proposal": hubclient.RuleProposalView{ID: "prop-1", Status: "rejected"},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/withdraw"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"proposal": hubclient.RuleProposalView{ID: "prop-1", Status: "withdrawn"},
			})
		}
	}, hubsync.CredentialKindOAuth)

	t.Run("reject", func(t *testing.T) {
		cmd := newRuleProposalsRejectCmd()
		require.NoError(t, cmd.Flags().Set("reason", "not needed"))
		out := captureStdout(t, func() {
			require.NoError(t, runRuleProposalsReject(cmd, []string{"prop-1"}))
		})
		assert.Contains(t, out, "Rule proposal rejected: prop-1 (status=rejected)")
	})

	t.Run("withdraw", func(t *testing.T) {
		cmd := newRuleProposalsWithdrawCmd()
		require.NoError(t, cmd.Flags().Set("reason", "superseded"))
		out := captureStdout(t, func() {
			require.NoError(t, runRuleProposalsWithdraw(cmd, []string{"prop-1"}))
		})
		assert.Contains(t, out, "Rule proposal withdrawn: prop-1 (status=withdrawn)")
	})
}

func TestRuleProposalsCLI_ExperimentOff404VsNotFound(t *testing.T) {
	t.Run("404 route not found explains hub.rule_proposals experiment is off", func(t *testing.T) {
		installRuleProposalsTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "route not found"},
			})
		}, hubsync.CredentialKindOAuth)

		cmd := newRuleProposalsListCmd()
		err := runRuleProposalsList(cmd, nil)
		require.Error(t, err)
		assert.Equal(t, errMsgRuleProposalsExperimentRequired, err.Error())
	})

	t.Run("404 Rule proposal not found is not misreported as experiment off", func(t *testing.T) {
		installRuleProposalsTestHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "not_found", "message": "Rule proposal not found"},
			})
		}, hubsync.CredentialKindOAuth)

		cmd := newRuleProposalsShowCmd()
		err := runRuleProposalsShow(cmd, []string{"missing-id"})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "hub.rule_proposals")
		assert.Contains(t, err.Error(), "Rule proposal not found")
	})
}

func TestTriggerCLI_Proposal202Messaging(t *testing.T) {
	const trigUUID = "11111111-2222-3333-4444-555555555555"
	const webhookUUID = "22222222-3333-4444-5555-666666666666"
	const propID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const decRef = "dec-row-777"

	write202 := func(w http.ResponseWriter, verb string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(hubclient.RuleProposalSubmitResponse{
			Proposed: true,
			Proposal: hubclient.RuleProposalView{
				ID:     propID,
				Verb:   verb,
				Status: "pending",
			},
			DecisionRef: decRef,
		})
	}

	installRuleProposalsTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]hubclient.TriggerPreset{{
				ID:          "github.command",
				Version:     1,
				Source:      "github",
				ActionKinds: []string{"message"},
				Fields:      []hubclient.TriggerPresetField{{Name: "command", Type: "string", Required: true}},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.CompiledTriggerPreset{
				Match: hubclient.CompiledTriggerMatch{
					Types: []string{"github.issue_comment.created"},
					Rules: []hubclient.CompiledTriggerRule{{Dialect: "cel", Expr: "event.attributes.command == 'review'"}},
				},
				Form: hubclient.CompiledTriggerForm{Preset: "github.command", Version: 1},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
			write202(w, "create")
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/projects/proj-1/triggers/"+trigUUID:
			write202(w, "update")
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers/"+trigUUID+"/pause":
			write202(w, "enable")
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers/"+trigUUID+"/resume":
			write202(w, "enable")
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/triggers/"+trigUUID:
			write202(w, "delete")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, hubsync.CredentialKindAgentToken)

	assertProposalOutput := func(t *testing.T, out string) {
		t.Helper()
		assert.Contains(t, out, "submitted for approval (proposal "+propID+", decision "+decRef+")")
		assert.Contains(t, out, "scion rule proposals show "+propID)
	}

	t.Run("trigger create 202 text", func(t *testing.T) {
		resetTriggerDispatchTestFlags(t)
		triggerName = "my-rule"
		triggerWebhookRef = webhookUUID
		triggerAgent = "lead"
		triggerMessage = "hello"

		out := captureStdout(t, func() {
			require.NoError(t, runTriggerCreate(nil, nil))
		})
		assertProposalOutput(t, out)
	})

	t.Run("trigger create 202 json", func(t *testing.T) {
		resetTriggerDispatchTestFlags(t)
		triggerName = "my-rule"
		triggerWebhookRef = webhookUUID
		triggerAgent = "lead"
		triggerMessage = "hello"
		outputJSONFlag = true

		out := captureStdout(t, func() {
			require.NoError(t, runTriggerCreate(nil, nil))
		})
		var decoded hubclient.RuleProposalSubmitResponse
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		assert.True(t, decoded.Proposed)
		assert.Equal(t, propID, decoded.Proposal.ID)
		assert.Equal(t, decRef, decoded.DecisionRef)
	})

	t.Run("trigger update 202", func(t *testing.T) {
		resetTriggerDispatchTestFlags(t)
		require.NoError(t, triggerUpdateCmd.Flags().Set("name", "renamed-rule"))
		t.Cleanup(func() {
			_ = triggerUpdateCmd.Flags().Set("name", "")
			triggerUpdateCmd.Flags().Lookup("name").Changed = false
		})
		out := captureStdout(t, func() {
			require.NoError(t, runTriggerUpdate(triggerUpdateCmd, []string{trigUUID}))
		})
		assertProposalOutput(t, out)
	})

	t.Run("trigger pause 202", func(t *testing.T) {
		outputJSONFlag = false
		out := captureStdout(t, func() {
			require.NoError(t, runTriggerPause(nil, []string{trigUUID}))
		})
		assertProposalOutput(t, out)
	})

	t.Run("trigger resume 202", func(t *testing.T) {
		outputJSONFlag = false
		out := captureStdout(t, func() {
			require.NoError(t, runTriggerResume(nil, []string{trigUUID}))
		})
		assertProposalOutput(t, out)
	})

	t.Run("trigger delete 202", func(t *testing.T) {
		outputJSONFlag = false
		out := captureStdout(t, func() {
			require.NoError(t, runTriggerDelete(nil, []string{trigUUID}))
		})
		assertProposalOutput(t, out)
	})

	t.Run("trigger preset apply 202", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		triggerPresetApplyName = "gh-cmd-review"
		triggerPresetApplyFields = []string{"command=review"}
		triggerPresetApplyAction = "message"
		triggerPresetApplyAgent = "lead"
		triggerPresetApplyMessage = "Review requested"

		out := captureStdout(t, func() {
			require.NoError(t, runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.command"}))
		})
		assertProposalOutput(t, out)
	})
}

func TestRuleProposals_AgentModeAndWindowsGate(t *testing.T) {
	for _, path := range []string{
		"rule",
		"rule.proposals",
		"rule.proposals.list",
		"rule.proposals.show",
		"rule.proposals.withdraw",
	} {
		assert.True(t, agentAllowed[path], "agentAllowed must include %s", path)
	}
	for _, path := range []string{
		"rule.proposals.approve",
		"rule.proposals.reject",
	} {
		assert.False(t, agentAllowed[path], "agentAllowed must NOT include human-only %s", path)
	}
	for _, path := range []string{
		"rule",
		"rule.proposals",
		"rule.proposals.list",
		"rule.proposals.show",
		"rule.proposals.approve",
		"rule.proposals.reject",
		"rule.proposals.withdraw",
	} {
		assert.True(t, windowsAllowed[path], "windowsAllowed must include %s", path)
	}
}
