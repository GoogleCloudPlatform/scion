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

	t.Run("--action react without --emoji fails", func(t *testing.T) {
		resetTriggerReactCLIFlags(t)
		createActionCollector.reset()
		require.NoError(t, triggerCreateCmd.Flags().Parse([]string{
			"--name", "missing-emoji",
			"--chat", convID,
			"--action", "react",
		}))

		_, _, err := buildCreateTriggerRequestWithAllow(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--emoji is required")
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

	renderOut := capture(func() {
		printTriggerRenderResult(&hubclient.TriggerRenderResponse{
			Slots: hubclient.TriggerRenderSlots{
				Emoji: &hubclient.TriggerRenderSlotResult{
					Rendered: "👍 (+1)",
					Used:     []hubclient.TriggerRenderUsedVar{},
				},
			},
		})
	})
	assert.Contains(t, renderOut, "Slot: emoji")
	assert.Contains(t, renderOut, "Rendered: 👍 (+1)")
}
