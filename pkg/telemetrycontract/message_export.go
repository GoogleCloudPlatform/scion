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

package telemetrycontract

import (
	"encoding/json"
	"fmt"
)

// MessageExportSchemaVersionV1 is the schema_version written to every
// MessageExportRecordV1 NDJSON line exported from the Hub messages table.
const MessageExportSchemaVersionV1 = 1

// MessageExportRecordV1 is the canonical allowlisted wire shape for Hub-exported
// message_events NDJSON lines under:
//
//	{hub_id}/analytics/v1/message_events/dt=YYYY-MM-DD/{ulid}.jsonl.gz
//
// Privacy invariant: zero free-text fields (msg, on_behalf_of, emails, names,
// paths, URLs) exist on this struct. Nullable columns serialize explicitly as
// JSON null (no omitempty); timestamps are RFC3339Nano UTC strings.
type MessageExportRecordV1 struct {
	SchemaVersion        int     `json:"schema_version"`
	ProducerBuild        string  `json:"producer_build"`
	HubID                string  `json:"hub_id"`
	MessageID            string  `json:"message_id"`
	ProjectID            string  `json:"project_id"`
	ConversationID       *string `json:"conversation_id"`
	ConversationSeq      *int64  `json:"conversation_seq"`
	EventTS              string  `json:"event_ts"`
	SenderKind           string  `json:"sender_kind"`
	SenderID             *string `json:"sender_id"`
	RecipientKind        string  `json:"recipient_kind"`
	RecipientID          *string `json:"recipient_id"`
	AgentID              *string `json:"agent_id"`
	IDRedacted           bool    `json:"id_redacted"`
	MsgType              string  `json:"msg_type"`
	Channel              *string `json:"channel"`
	IsBookkeeping        bool    `json:"is_bookkeeping"`
	Urgent               bool    `json:"urgent"`
	Broadcasted          bool    `json:"broadcasted"`
	ChatV2Origin         bool    `json:"chat_v2_origin"`
	FanoutCopy           bool    `json:"fanout_copy"`
	FanoutPrimaryID      *string `json:"fanout_primary_id"`
	ReplyToMessageID     *string `json:"reply_to_message_id"`
	SourceConversationID *string `json:"source_conversation_id"`
	SourceMessageID      *string `json:"source_message_id"`
	SenderProjectID      *string `json:"sender_project_id"`
	RecipientProjectID   *string `json:"recipient_project_id"`
	IsScheduled          bool    `json:"is_scheduled"`
	IsTriggered          bool    `json:"is_triggered"`
	IsDelegated          bool    `json:"is_delegated"`
	MsgBytes             int64   `json:"msg_bytes"`
}

// Normalize returns a copy of r with SchemaVersion defaulted to
// MessageExportSchemaVersionV1 (when zero) and ProducerBuild defaulted to
// "unknown" (when empty).
func (r MessageExportRecordV1) Normalize() MessageExportRecordV1 {
	if r.SchemaVersion == 0 {
		r.SchemaVersion = MessageExportSchemaVersionV1
	}
	if r.ProducerBuild == "" {
		r.ProducerBuild = "unknown"
	}
	if r.SenderKind == "" {
		r.SenderKind = "unknown"
	}
	if r.RecipientKind == "" {
		r.RecipientKind = "unknown"
	}
	if r.MsgType == "" {
		r.MsgType = "unknown"
	}
	if r.MsgBytes < 0 {
		r.MsgBytes = 0
	}
	return r
}

// MarshalNDJSONLine encodes r (after Normalize) as a single compact JSON object
// without a trailing newline, suitable for NDJSON export streams.
func (r MessageExportRecordV1) MarshalNDJSONLine() ([]byte, error) {
	norm := r.Normalize()
	if norm.SchemaVersion != MessageExportSchemaVersionV1 {
		return nil, fmt.Errorf("message export record: unsupported schema_version %d", norm.SchemaVersion)
	}
	if norm.MessageID == "" {
		return nil, fmt.Errorf("message export record: message_id is required (dedupe key must not be empty)")
	}
	return json.Marshal(norm)
}
