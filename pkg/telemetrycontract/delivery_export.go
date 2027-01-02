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

// DeliveryExportSchemaVersionV1 is the schema_version written to every
// DeliveryExportRecordV1 NDJSON line exported from Hub conduit delivery paths.
const DeliveryExportSchemaVersionV1 = 1

// DeliveryMessageLinkV1 links one verified bound message row to a conduit
// delivery attempt so BigQuery can explode message_links into
// curated_delivery_messages with bind-time message_created_at provenance.
type DeliveryMessageLinkV1 struct {
	MessageID        string `json:"message_id"`
	MessageCreatedAt string `json:"message_created_at"`
}

// DeliveryExportRecordV1 is the canonical allowlisted wire shape for
// Hub-exported delivery_events NDJSON lines under:
//
//	{hub_id}/analytics/v1/delivery_events/dt=YYYY-MM-DD/{ulid}.jsonl.gz
//
// Privacy invariant: zero free-text fields (req.Text, ReadyDiag.Detail, error
// strings, emails, names, paths, URLs) exist on this struct. Nullable scalar
// fields serialize as JSON null unless marked omitempty (harness_config_hash,
// latency_ms, text_bytes); message_links uses omitempty (omitted when empty,
// which BigQuery loads as an empty REPEATED array); timestamps are RFC3339Nano
// UTC strings.
type DeliveryExportRecordV1 struct {
	SchemaVersion     int                     `json:"schema_version"`
	ProducerBuild     string                  `json:"producer_build"`
	HubID             string                  `json:"hub_id"`
	EventID           string                  `json:"event_id"`
	DeliveryID        string                  `json:"delivery_id"`
	EventTS           string                  `json:"event_ts"`
	Source            string                  `json:"source"`
	ProjectID         string                  `json:"project_id"`
	AgentID           string                  `json:"agent_id"`
	RunID             *string                 `json:"run_id"`
	BrokerID          *string                 `json:"broker_id"`
	HarnessConfig     *string                 `json:"harness_config"`
	HarnessConfigHash *string                 `json:"harness_config_hash,omitempty"`
	Op                *string                 `json:"op"`
	HTTPStatus        *int64                  `json:"http_status"`
	Stage             *string                 `json:"stage"`
	Outcome           string                  `json:"outcome"`
	BindVerified      bool                    `json:"bind_verified"`
	Reason            *string                 `json:"reason"`
	ReadyReason       *string                 `json:"ready_reason"`
	Replayed          bool                    `json:"replayed"`
	Held              bool                    `json:"held"`
	LatencyMS         *int64                  `json:"latency_ms,omitempty"`
	MessageCount      int64                   `json:"message_count"`
	TextBytes         *int64                  `json:"text_bytes,omitempty"`
	Verified          *bool                   `json:"verified"`
	Verify            *string                 `json:"verify"`
	Attempts          *int64                  `json:"attempts"`
	MessageLinks      []DeliveryMessageLinkV1 `json:"message_links,omitempty"`
}

// Normalize returns a copy of r with SchemaVersion defaulted to
// DeliveryExportSchemaVersionV1 (when zero), ProducerBuild defaulted to
// "unknown" (when empty), Source defaulted to "other", and Outcome defaulted
// to "unknown". Empty or nil MessageLinks are omitted via omitempty.
func (r DeliveryExportRecordV1) Normalize() DeliveryExportRecordV1 {
	if r.SchemaVersion == 0 {
		r.SchemaVersion = DeliveryExportSchemaVersionV1
	}
	if r.ProducerBuild == "" {
		r.ProducerBuild = "unknown"
	}
	if r.Source == "" {
		r.Source = "other"
	}
	if r.Outcome == "" {
		r.Outcome = "unknown"
	}
	return r
}

// MarshalNDJSONLine encodes r (after Normalize) as a single compact JSON object
// without a trailing newline, suitable for NDJSON export streams.
func (r DeliveryExportRecordV1) MarshalNDJSONLine() ([]byte, error) {
	norm := r.Normalize()
	if norm.SchemaVersion != DeliveryExportSchemaVersionV1 {
		return nil, fmt.Errorf("delivery export record: unsupported schema_version %d", norm.SchemaVersion)
	}
	if norm.EventID == "" {
		return nil, fmt.Errorf("delivery export record: event_id is required (dedupe key must not be empty)")
	}
	return json.Marshal(norm)
}
