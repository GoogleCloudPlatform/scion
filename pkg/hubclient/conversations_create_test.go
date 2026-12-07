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

package hubclient

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateConversationRequest_ParticipantsJSON(t *testing.T) {
	t.Run("omits participants when empty", func(t *testing.T) {
		b, err := json.Marshal(CreateConversationRequest{
			DisplayName: "Design",
			ProjectID:   "proj-1",
			Kind:        "group",
		})
		require.NoError(t, err)
		assert.NotContains(t, string(b), "participants")
	})

	t.Run("marshals participants when provided", func(t *testing.T) {
		req := CreateConversationRequest{
			DisplayName: "Design",
			ProjectID:   "proj-1",
			Kind:        "group",
			Participants: []AddParticipantRequest{
				{PrincipalKind: "agent", PrincipalID: "worker-1"},
				{PrincipalKind: "user", PrincipalID: "alice@example.com"},
			},
		}
		b, err := json.Marshal(req)
		require.NoError(t, err)

		var decoded CreateConversationRequest
		require.NoError(t, json.Unmarshal(b, &decoded))
		assert.Equal(t, req.Participants, decoded.Participants)
	})
}
