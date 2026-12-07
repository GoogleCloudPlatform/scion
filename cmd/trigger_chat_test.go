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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerCreate_ChatSourceFlags(t *testing.T) {
	origName := triggerName
	origWebhook := triggerWebhookRef
	origGitHub := triggerGitHubSource
	origChat := triggerChatSource
	origConv := triggerChatConversation
	origIncAgent := triggerIncludeAgentMsgs
	origTypes := triggerMatchTypes
	origAgent := triggerAgent
	origMsg := triggerMessage
	defer func() {
		triggerName = origName
		triggerWebhookRef = origWebhook
		triggerGitHubSource = origGitHub
		triggerChatSource = origChat
		triggerChatConversation = origConv
		triggerIncludeAgentMsgs = origIncAgent
		triggerMatchTypes = origTypes
		triggerAgent = origAgent
		triggerMessage = origMsg
	}()

	triggerName = "chat-ops"
	triggerWebhookRef = ""
	triggerGitHubSource = false
	triggerChatSource = true
	triggerChatConversation = "conv:11111111-1111-1111-1111-111111111111"
	triggerIncludeAgentMsgs = true
	triggerMatchTypes = []string{"chat.message.text"}
	triggerAgent = "lead"
	triggerMessage = "check chat message"

	req, err := buildCreateTriggerRequest()
	require.NoError(t, err)
	assert.Equal(t, "chat", req.Source.Kind)
	assert.Equal(t, "11111111-1111-1111-1111-111111111111", req.Source.ID)
	assert.True(t, req.IncludeAgentMessages)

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

	bindCmd, _, err := chatCmd.Find([]string{"bind"})
	require.NoError(t, err)
	require.Equal(t, "bind", bindCmd.Name())
	assert.Error(t, bindCmd.Args(bindCmd, nil), "bind requires 1 conversation-id arg")
	assert.NoError(t, bindCmd.Args(bindCmd, []string{"11111111-1111-1111-1111-111111111111"}))

	bindingsCmd, _, err := chatCmd.Find([]string{"bindings"})
	require.NoError(t, err)
	require.Equal(t, "bindings", bindingsCmd.Name())
	assert.NoError(t, bindingsCmd.Args(bindingsCmd, nil))
	assert.Error(t, bindingsCmd.Args(bindingsCmd, []string{"extra"}), "bindings accepts no positional args")

	unbindCmd, _, err := chatCmd.Find([]string{"unbind"})
	require.NoError(t, err)
	require.Equal(t, "unbind", unbindCmd.Name())
	assert.Error(t, unbindCmd.Args(unbindCmd, nil), "unbind requires 1 conversation-or-binding-id arg")
	assert.NoError(t, unbindCmd.Args(unbindCmd, []string{"bind-1"}))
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
