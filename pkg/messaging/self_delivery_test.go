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

package messaging

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsSelfDelivery(t *testing.T) {
	tests := []struct {
		name      string
		sender    PrincipalRef
		recipient PrincipalRef
		delegated bool
		want      bool
	}{
		{
			name:      "same-id non-delegated agent",
			sender:    AgentPrincipalRef("agent-1"),
			recipient: AgentPrincipalRef("agent-1"),
			delegated: false,
			want:      true,
		},
		{
			name:      "delegated same-id agent is never self",
			sender:    AgentPrincipalRef("agent-1"),
			recipient: AgentPrincipalRef("agent-1"),
			delegated: true,
			want:      false,
		},
		{
			name:      "copy or DM to another agent",
			sender:    AgentPrincipalRef("agent-1"),
			recipient: AgentPrincipalRef("agent-2"),
			delegated: false,
			want:      false,
		},
		{
			name:      "scheduled self-callback with recorded agent principal equal to recipient",
			sender:    AgentPrincipalRef("agent-sched-1"),
			recipient: AgentPrincipalRef("agent-sched-1"),
			delegated: false,
			want:      true,
		},
		{
			name:      "scheduler system identity is never self",
			sender:    PrincipalRef("system:scheduler"),
			recipient: AgentPrincipalRef("agent-1"),
			delegated: false,
			want:      false,
		},
		{
			name:      "schedule with foreign user principal",
			sender:    PrincipalRef("user:user-1"),
			recipient: AgentPrincipalRef("agent-1"),
			delegated: false,
			want:      false,
		},
		{
			name:      "same-id user principal is not agent self-delivery",
			sender:    PrincipalRef("user:user-1"),
			recipient: PrincipalRef("user:user-1"),
			delegated: false,
			want:      false,
		},
		{
			name:      "same-id system principal is not agent self-delivery",
			sender:    PrincipalRef("system:scheduler"),
			recipient: PrincipalRef("system:scheduler"),
			delegated: false,
			want:      false,
		},
		{
			name:      "empty sender",
			sender:    "",
			recipient: AgentPrincipalRef("agent-1"),
			delegated: false,
			want:      false,
		},
		{
			name:      "empty recipient",
			sender:    AgentPrincipalRef("agent-1"),
			recipient: "",
			delegated: false,
			want:      false,
		},
		{
			name:      "both empty",
			sender:    "",
			recipient: "",
			delegated: false,
			want:      false,
		},
		{
			name:      "malformed agent ref without id",
			sender:    PrincipalRef("agent:"),
			recipient: PrincipalRef("agent:"),
			delegated: false,
			want:      false,
		},
		{
			name:      "unknown prefix",
			sender:    PrincipalRef("bot:agent-1"),
			recipient: PrincipalRef("bot:agent-1"),
			delegated: false,
			want:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsSelfDelivery(tc.sender, tc.recipient, tc.delegated))
		})
	}
}

func TestAgentPrincipalRef(t *testing.T) {
	assert.Equal(t, PrincipalRef(""), AgentPrincipalRef(""))
	assert.Equal(t, PrincipalRef("agent:abc-123"), AgentPrincipalRef("abc-123"))
}
