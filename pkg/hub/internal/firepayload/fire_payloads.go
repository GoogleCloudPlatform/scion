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

package firepayload

// MessageHistorySpec configures the preceding conversation history window
// attached to chat-source trigger message deliveries (ptone/scion#10794, H1).
type MessageHistorySpec struct {
	Messages int    `json:"messages,omitempty"`
	Since    string `json:"since,omitempty"`
}

// MessageEventPayload is the JSON payload for "message" type scheduled events
// and event triggers (Stage 2 §5.7, §6.1).
// Offline, QueueTTLSeconds, UntrustedVars, and History are trigger-only and
// refused for schedules at authoring.
type MessageEventPayload struct {
	AgentID   string `json:"agentId,omitempty"`
	AgentName string `json:"agentName,omitempty"`
	Message   string `json:"message"`
	Interrupt bool   `json:"interrupt,omitempty"`
	Plain     bool   `json:"plain,omitempty"`
	// Wake resumes a suspended target before delivery (ptone/scion#7734),
	// through the shared direct-message wake path. The fire needs the
	// permission a direct-message wake needs, under the event's
	// authorization revision (authorizeScheduledWake).
	Wake bool `json:"wake,omitempty"`
	// Offline configures behavior when a trigger's target agent is offline:
	// "skip" (default; Stage 1 behavior), "queue" (Stage 2 §6.1), or "start"
	// (ptone/scion#10795: start from Template when target is stopped or absent).
	Offline string `json:"offline,omitempty"`
	// QueueTTLSeconds bounds how long an offline-queued trigger message waits
	// for its target agent before expiring (60..172800, default 86400; §6.1).
	QueueTTLSeconds int `json:"queueTtlSeconds,omitempty"`
	// Template is the named agent template used when Offline is "start"
	// (ptone/scion#10795). Required when Offline is "start"; disallowed otherwise.
	Template string `json:"template,omitempty"`
	// GithubToken, AgentRole, AgentRoleSource, and NoAuth mirror dispatch_agent
	// role/credential ladder fields when Offline is "start" (ptone/scion#10795).
	GithubToken     string `json:"githubToken,omitempty"`
	AgentRole       string `json:"agentRole,omitempty"`
	AgentRoleSource string `json:"agentRoleSource,omitempty"`
	NoAuth          bool   `json:"noAuth,omitempty"`
	// UntrustedVars lists untrusted event variable paths (or trailing ".*"
	// prefixes) explicitly opted in for message-slot template rendering (§5.7).
	UntrustedVars []string `json:"untrustedVars,omitempty"`
	// History configures the preceding conversation history window for
	// chat-source triggers (ptone/scion#10794, H1).
	History *MessageHistorySpec `json:"history,omitempty"`
}

// DispatchAgentAckComment configures the post-fire GitHub acknowledgement
// comment posted as the App after a fired dispatch_agent trigger (Stage 3 §7.2).
type DispatchAgentAckComment struct {
	Body string `json:"body"`
}

// DispatchAgentEventPayload is the JSON payload for "dispatch_agent" actions
// on both scheduled events/schedules and event triggers (Stage 2 design §5.1).
// Schedules accept only agentName, template, task, branch, and noAuth; the
// remaining fields are trigger-only and refused for schedules at authoring.
type DispatchAgentEventPayload struct {
	AgentName       string                   `json:"agentName,omitempty"`
	NameConflict    string                   `json:"nameConflict,omitempty"`
	Template        string                   `json:"template,omitempty"`
	Task            string                   `json:"task,omitempty"`
	Branch          string                   `json:"branch,omitempty"`
	Labels          map[string]string        `json:"labels,omitempty"`
	Ephemeral       bool                     `json:"ephemeral,omitempty"`
	GithubToken     string                   `json:"githubToken,omitempty"`
	AgentRole       string                   `json:"agentRole,omitempty"`
	AgentRoleSource string                   `json:"agentRoleSource,omitempty"`
	ReuseMessage    string                   `json:"reuseMessage,omitempty"`
	AckComment      *DispatchAgentAckComment `json:"ackComment,omitempty"`
	UntrustedVars   []string                 `json:"untrustedVars,omitempty"`
	NoAuth          bool                     `json:"noAuth,omitempty"`
}
