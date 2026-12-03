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

// UsageExportSchemaVersionV1 is the schema_version written to every
// UsageExportRecordV1 NDJSON line exported from the Hub usage_events table.
const UsageExportSchemaVersionV1 = 1

// UsageExportRecordV1 is the canonical wire shape for Hub-exported usage_events
// NDJSON lines under {hub_id}/analytics/v1/usage_events/dt=YYYY-MM-DD/{ulid}.jsonl.gz.
//
// It carries every usage_events column except the internal UUID primary key `id`,
// using snake_case JSON field names matching the Ent schema, plus schema_version=1.
// Nullable columns serialize explicitly as JSON null (no omitempty); timestamps are
// RFC3339Nano UTC strings; array columns serialize as JSON arrays (empty [], never null).
type UsageExportRecordV1 struct {
	SchemaVersion        int      `json:"schema_version"`
	HubID                string   `json:"hub_id"`
	EventID              string   `json:"event_id"`
	RunID                string   `json:"run_id"`
	ProjectID            string   `json:"project_id"`
	AgentID              string   `json:"agent_id"`
	BillingUserID        *string  `json:"billing_user_id"`
	BrokerID             string   `json:"broker_id"`
	Harness              string   `json:"harness"`
	Model                string   `json:"model"`
	ModelSource          string   `json:"model_source"`
	UsageSource          string   `json:"usage_source"`
	SourceKind           string   `json:"source_kind"`
	SourceIdentity       string   `json:"source_identity"`
	NativeRequestID      *string  `json:"native_request_id"`
	SessionIDHash        *string  `json:"session_id_hash"`
	Status               string   `json:"status"`
	Calls                int64    `json:"calls"`
	Input                *int64   `json:"input"`
	Output               *int64   `json:"output"`
	CacheRead            *int64   `json:"cache_read"`
	CacheWrite           *int64   `json:"cache_write"`
	CacheWrite1h         *int64   `json:"cache_write_1h"`
	Reasoning            *int64   `json:"reasoning"`
	TokenStatus          string   `json:"token_status"`
	MalformedFields      []string `json:"malformed_fields"`
	ReportedCostMicros   *int64   `json:"reported_cost_micros"`
	ReportedCostCurrency *string  `json:"reported_cost_currency"`
	ReportedCostSource   *string  `json:"reported_cost_source"`
	EventTS              string   `json:"event_ts"`
	ReceivedAt           string   `json:"received_at"`
	ProducerEpoch        string   `json:"producer_epoch"`
	ProducerSeq          int64    `json:"producer_seq"`
	Anomalous            bool     `json:"anomalous"`
	ChargedGroupIDs      []string `json:"charged_group_ids"`
	RelocatedFromHubID   *string  `json:"relocated_from_hub_id"`
	// Source provenance persisted at ingest; null on rows ingested before
	// these columns existed (additive, schema_version stays 1).
	InputDerivation     *string `json:"input_derivation"`
	IdentityAmbiguous   *bool   `json:"identity_ambiguous"`
	SourceOccurrence    *int64  `json:"source_occurrence"`
	SourceEventID       *string `json:"source_event_id"`
	SourceSchemaVersion *string `json:"source_schema_version"`
}

// Normalize returns a copy of r with SchemaVersion set to
// UsageExportSchemaVersionV1 (when zero) and nil slices replaced with empty
// slices so JSON encoding always emits [] rather than null.
func (r UsageExportRecordV1) Normalize() UsageExportRecordV1 {
	if r.SchemaVersion == 0 {
		r.SchemaVersion = UsageExportSchemaVersionV1
	}
	if r.MalformedFields == nil {
		r.MalformedFields = []string{}
	}
	if r.ChargedGroupIDs == nil {
		r.ChargedGroupIDs = []string{}
	}
	return r
}

// MarshalNDJSONLine encodes r (after Normalize) as a single compact JSON object
// without a trailing newline, suitable for NDJSON export streams.
func (r UsageExportRecordV1) MarshalNDJSONLine() ([]byte, error) {
	norm := r.Normalize()
	if norm.SchemaVersion != UsageExportSchemaVersionV1 {
		return nil, fmt.Errorf("usage export record: unsupported schema_version %d", norm.SchemaVersion)
	}
	return json.Marshal(norm)
}
