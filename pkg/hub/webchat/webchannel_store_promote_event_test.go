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

package webchat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDMPromotedEvent verifies the DMPromotedEvent struct serialization.
func TestDMPromotedEvent(t *testing.T) {
	evt := DMPromotedEvent{
		OldConversationKey: "dm:agent:a1:user:u1",
		NewTopic: WebChatTopic{
			ID:        "topic-1",
			ProjectID: "proj-1",
			Name:      "Test Thread",
		},
	}
	data, err := json.Marshal(evt)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(data, &wire))
	require.Equal(t, "dm:agent:a1:user:u1", wire["oldConversationKey"])
	topic, ok := wire["newTopic"].(map[string]any)
	require.True(t, ok, "expected newTopic object in %s", data)
	require.Equal(t, "topic-1", topic["id"])
	require.Equal(t, "proj-1", topic["projectId"])
	require.Equal(t, "Test Thread", topic["name"])
}
