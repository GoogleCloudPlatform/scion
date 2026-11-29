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

// AgentPrincipalRef returns the canonical PrincipalRef ("agent:<id>") for an
// agent ID, or "" if agentID is empty.
func AgentPrincipalRef(agentID string) PrincipalRef {
	if agentID == "" {
		return ""
	}
	return PrincipalRef("agent:" + agentID)
}

// IsSelfDelivery reports whether a delivery unit represents an agent delivering
// a message to itself under its own non-delegated identity (CLI-SH §3.7,
// ptone/scion#9950).
//
// Classification is strictly server-derived from sender and recipient
// principals plus the delegation flag — never from message body, attributes,
// thread_id, or conversation_ref:
//   - delegated credentials are never self (delegated == true -> false);
//   - both sender and recipient must be valid "agent:<id>" PrincipalRefs with
//     matching non-empty IDs;
//   - for a scheduled self-callback, callers must pass the schedule's RECORDED
//     principal as sender, never the scheduler identity ("system:scheduler").
//
// The agent-DM message-policy gate consumes this helper once at delivery-unit
// construction; R4's conversation-trigger emission filter will consume it as
// well (ptone/scion#994 Stage 4; not yet wired).
func IsSelfDelivery(sender, recipient PrincipalRef, delegated bool) bool {
	if delegated {
		return false
	}
	if ValidatePrincipalRef(sender) != nil || ValidatePrincipalRef(recipient) != nil {
		return false
	}
	if sender.PrincipalKind() != "agent" || recipient.PrincipalKind() != "agent" {
		return false
	}
	return sender.PrincipalID() != "" && sender.PrincipalID() == recipient.PrincipalID()
}
