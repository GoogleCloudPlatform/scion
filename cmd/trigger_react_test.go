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
	"io"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func resetTriggerReactCLIFlags(t *testing.T) {
	t.Helper()
	reset := func() {
		createActionCollector.reset()
		triggerCreateCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
		triggerName = ""
		triggerDescription = ""
		triggerChatRef = ""
		triggerWebhookRef = ""
		triggerGitHubSource = false
		triggerLifecycleSource = false
		triggerIncludeAgentMsgs = false
		triggerMatchTypes = nil
		triggerWhereRules = nil
		triggerWhereFile = ""
		triggerAction = "message"
		triggerAgent = ""
		triggerMessage = ""
		triggerEmoji = ""
		triggerByAnswer = nil
		triggerComment = ""
		triggerReplyInThread = false
		triggerDispatch = dispatchAgentFlagValues{}
	}
	reset()
	t.Cleanup(reset)
}

func TestTriggerCreateCLI_ReactActionAndValidation(t *testing.T) {
	convID := uuid.NewString()

	t.Run("chat trigger with --action react --emoji builds TriggerActionSpec", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "ack-react",
			"--chat", convID,
			"--action", "react",
			"--emoji", "👍",
		}))

		req, _, err := buildCreateTriggerRequestWithAllow(false)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerSourceKindChat, req.Source.Kind)
		assert.Equal(t, convID, req.Source.ID)
		assert.Equal(t, store.TriggerActionReact, req.Action.Type)
		assert.Equal(t, "👍", req.Action.Emoji)
	})

	t.Run("repeatable action groups: react first then message", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "ack-then-msg",
			"--chat", convID,
			"--action", "react",
			"--emoji", "+1",
			"--action", "message",
			"--agent", "lead",
			"--message", "Acknowledged",
		}))

		req, _, err := buildCreateTriggerRequestWithAllow(false)
		require.NoError(t, err)
		require.Len(t, req.Actions, 2)
		assert.Equal(t, store.TriggerActionReact, req.Actions[0].Type)
		assert.Equal(t, "+1", req.Actions[0].Emoji)
		assert.Equal(t, store.TriggerActionMessage, req.Actions[1].Type)
		assert.Equal(t, "lead", req.Actions[1].AgentName)
	})

	t.Run("--action react without --emoji or --by-answer fails", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "missing-emoji",
			"--chat", convID,
			"--action", "react",
		}))

		_, _, err := buildCreateTriggerRequestWithAllow(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--emoji or --by-answer is required")
	})

	t.Run("chat trigger with --action react --by-answer builds TriggerActionSpec without emoji fallback", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "choice-react",
			"--chat", convID,
			"--action", "react",
			"--by-answer", "ack=👍",
			"--by-answer", "agree=❤️",
			"--by-answer", "humor=😄",
		}))

		req, _, err := buildCreateTriggerRequestWithAllow(false)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerActionReact, req.Action.Type)
		assert.Empty(t, req.Action.Emoji)
		assert.Equal(t, map[string]string{
			"ack":   "👍",
			"agree": "❤️",
			"humor": "😄",
		}, req.Action.ByAnswer)
	})

	t.Run("chat trigger with --action react --by-answer and --emoji fallback", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "choice-react-fallback",
			"--chat", convID,
			"--action", "react",
			"--by-answer", "agree=heart",
			"--emoji", "+1",
		}))

		req, _, err := buildCreateTriggerRequestWithAllow(false)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerActionReact, req.Action.Type)
		assert.Equal(t, "+1", req.Action.Emoji)
		assert.Equal(t, map[string]string{"agree": "heart"}, req.Action.ByAnswer)
	})

	t.Run("invalid and duplicate --by-answer flags fail", func(t *testing.T) {
		for _, args := range [][]string{
			{"--name", "bad-1", "--chat", convID, "--action", "react", "--by-answer", "ack"},
			{"--name", "bad-2", "--chat", convID, "--action", "react", "--by-answer", "=👍"},
			{"--name", "bad-3", "--chat", convID, "--action", "react", "--by-answer", "ack="},
			{"--name", "bad-4", "--chat", convID, "--action", "react", "--by-answer", "ack=👍", "--by-answer", "ack=❤️"},
		} {
			resetTriggerReactCLIFlags(t)
			createActionCollector.reset()
			require.NoError(t, triggerCreateCmd.Flags().Parse(args))
			_, _, err := buildCreateTriggerRequestWithAllow(false)
			require.Error(t, err, "args=%v", args)
		}
	})

	t.Run("--by-answer with --action message fails", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "bad-by-answer-flag",
			"--chat", convID,
			"--action", "message",
			"--agent", "lead",
			"--message", "hi",
			"--by-answer", "ack=👍",
		}))

		_, _, err := buildCreateTriggerRequestWithAllow(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--by-answer cannot be used with --action message")
	})

	t.Run("--action react with --agent fails", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "bad-agent-flag",
			"--chat", convID,
			"--action", "react",
			"--emoji", "👍",
			"--agent", "lead",
		}))

		_, _, err := buildCreateTriggerRequestWithAllow(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--agent cannot be used with --action react")
	})

	t.Run("--emoji with --action message fails", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "bad-emoji-flag",
			"--chat", convID,
			"--action", "message",
			"--agent", "lead",
			"--message", "hi",
			"--emoji", "👍",
		}))

		_, _, err := buildCreateTriggerRequestWithAllow(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--emoji cannot be used with --action message")
	})
}

func TestTriggerRenderAndSummary_ReactAction(t *testing.T) {
	// Capture stdout from printTriggerActionSummary and printTriggerRenderText.
	capture := func(fn func()) string {
		old := os.Stdout
		r, w, err := os.Pipe()
		require.NoError(t, err)
		os.Stdout = w
		fn()
		require.NoError(t, w.Close())
		os.Stdout = old
		var buf bytes.Buffer
		_, err = io.Copy(&buf, r)
		require.NoError(t, err)
		return buf.String()
	}

	summaryOut := capture(func() {
		printTriggerActionSummary(hubclient.TriggerActionSpec{
			Type:      store.TriggerActionReact,
			Emoji:     "👍",
			EmojiName: "+1",
		})
	})
	assert.Contains(t, summaryOut, "Action:  react")
	assert.Contains(t, summaryOut, "Emoji:   👍 (+1)")

	byAnswerSummaryOut := capture(func() {
		printTriggerActionSummary(hubclient.TriggerActionSpec{
			Type: store.TriggerActionReact,
			ByAnswer: map[string]string{
				"humor": "😄",
				"ack":   "👍",
				"agree": "❤️",
			},
		})
	})
	assert.Contains(t, byAnswerSummaryOut, "Action:  react")
	assert.Contains(t, byAnswerSummaryOut, "Map:     ack=👍, agree=❤️, humor=😄")

	renderOut := capture(func() {
		printTriggerRenderResult(&hubclient.TriggerRenderResponse{
			Slots: hubclient.TriggerRenderSlots{
				Emoji: &hubclient.TriggerRenderSlotResult{
					Rendered: "ack=👍, agree=❤️, humor=😄",
					Used:     []hubclient.TriggerRenderUsedVar{},
				},
			},
		})
	})
	assert.Contains(t, renderOut, "Slot: emoji")
	assert.Contains(t, renderOut, "Rendered: ack=👍, agree=❤️, humor=😄")
}

func TestTriggerPresetApplyCLI_AutoReactByAnswer(t *testing.T) {
	resetTriggerPresetFlags(t)
	triggerPresetApplyEmoji = ""
	triggerPresetApplyByAnswer = nil
	t.Cleanup(func() {
		triggerPresetApplyEmoji = ""
		triggerPresetApplyByAnswer = nil
	})

	triggerPresetApplyName = "auto-react-group"
	triggerPresetApplyAction = "react"
	triggerPresetApplyByAnswer = []string{"ack=👍", "agree=❤️", "humor=😄"}

	action, _, err := validateTriggerPresetApplyAction(nil, false)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerActionReact, action.Type)
	assert.Empty(t, action.Emoji)
	assert.Equal(t, map[string]string{
		"ack":   "👍",
		"agree": "❤️",
		"humor": "😄",
	}, action.ByAnswer)
}

func TestTriggerPresetApplyCLI_RejectsReactFlagsOnNonReactActions(t *testing.T) {
	actions := []struct {
		name      string
		rawAction string
		wantLabel string
		setup     func()
	}{
		{
			name:      "message",
			rawAction: "message",
			wantLabel: "message",
			setup: func() {
				triggerPresetApplyAgent = "lead"
				triggerPresetApplyMessage = "hi"
			},
		},
		{
			name:      "dispatch-agent",
			rawAction: "dispatch-agent",
			wantLabel: "dispatch-agent",
			setup: func() {
				triggerPresetApplyDispatchFlags.template = "default"
				triggerPresetApplyDispatchFlags.task = "review"
			},
		},
		{
			name:      "github.comment",
			rawAction: "github.comment",
			wantLabel: "github.comment",
			setup: func() {
				triggerPresetApplyComment = "hello"
			},
		},
	}

	for _, tc := range actions {
		t.Run(tc.name+"_rejects_emoji", func(t *testing.T) {
			resetTriggerPresetFlags(t)
			triggerPresetApplyEmoji = ""
			triggerPresetApplyByAnswer = nil
			t.Cleanup(func() {
				triggerPresetApplyEmoji = ""
				triggerPresetApplyByAnswer = nil
			})
			triggerPresetApplyName = "test-preset"
			triggerPresetApplyAction = tc.rawAction
			tc.setup()
			triggerPresetApplyEmoji = "👍"

			_, _, err := validateTriggerPresetApplyAction(nil, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--emoji cannot be used with --action "+tc.wantLabel)
		})

		t.Run(tc.name+"_rejects_by_answer", func(t *testing.T) {
			resetTriggerPresetFlags(t)
			triggerPresetApplyEmoji = ""
			triggerPresetApplyByAnswer = nil
			t.Cleanup(func() {
				triggerPresetApplyEmoji = ""
				triggerPresetApplyByAnswer = nil
			})
			triggerPresetApplyName = "test-preset"
			triggerPresetApplyAction = tc.rawAction
			tc.setup()
			triggerPresetApplyByAnswer = []string{"ack=👍"}

			_, _, err := validateTriggerPresetApplyAction(nil, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--by-answer cannot be used with --action "+tc.wantLabel)
		})
	}
}
