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

package l1

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// reservedUsageRecordKeys lists every lowercase key owned by the stamper on
// Tier A usage_records rows. Any converter-supplied key matching one of these
// case-insensitively is dropped before stamping (Go and BigQuery match
// field names case-insensitively).
var reservedUsageRecordKeys = map[string]struct{}{
	"hub_id":                {},
	"origin_hub_id":         {},
	"project_id":            {},
	"billing_user_id":       {},
	"agent_id":              {},
	"agent_slug":            {},
	"parent_agent_id":       {},
	"run_id":                {},
	"launch_id":             {},
	"harness_config":        {},
	"harness_config_digest": {},
	"template":              {},
	"template_digest":       {},
	"labels":                {},
	"release_seq":           {},
	"chunk_id":              {},
	"row_ordinal":           {},
	"trajectory_gcs_uri":    {},
}

// StampedUsageRecordFields defines the typed Go wire shape of the attribution
// and release-metadata fields stamped onto every Tier A usage_records JSONL
// row by StampUsageRecordMap. Downstream BigQuery schema contract tests reflect
// over this struct alongside telemetrycontract.UsageRecord.
type StampedUsageRecordFields struct {
	HubID               string    `json:"hub_id"`
	OriginHubID         string    `json:"origin_hub_id"`
	ProjectID           string    `json:"project_id"`
	BillingUserID       *string   `json:"billing_user_id"`
	AgentID             string    `json:"agent_id"`
	AgentSlug           *string   `json:"agent_slug"`
	ParentAgentID       *string   `json:"parent_agent_id"`
	RunID               string    `json:"run_id"`
	LaunchID            *string   `json:"launch_id"`
	HarnessConfig       string    `json:"harness_config"`
	HarnessConfigDigest *string   `json:"harness_config_digest"`
	Template            string    `json:"template"`
	TemplateDigest      *string   `json:"template_digest"`
	Labels              []LabelKV `json:"labels"`
	ReleaseSeq          int       `json:"release_seq"`
	ChunkID             string    `json:"chunk_id"`
	RowOrdinal          int64     `json:"row_ordinal"`
	TrajectoryGCSURI    *string   `json:"trajectory_gcs_uri"`
}

// SessionIndexSchemaVersion is the schema_version stamped onto completion
// marker / session index documents (contract-v3 §C).
const SessionIndexSchemaVersion = 1

// FailedMarkerSchemaVersion is the schema_version stamped onto negative
// (poison-persistence) failure marker documents (contract-v3 §F).
const FailedMarkerSchemaVersion = 1

// AttemptMarkerSchemaVersion is the schema_version stamped onto per-attempt
// failure marker documents (contract-v3 §F).
const AttemptMarkerSchemaVersion = 1

// FailedMarker is written at
// trajectories/v1/atif/project={p}/agent={a}/run={r}/failed.p{pv}.s{seq}.json
// when a run fails permanently or exhausts attempt-counted retries so
// subsequent invocations skip the snapshot from listing alone.
// It contains no wall-clock timestamp or binary converter_version so concurrent
// or repeated runs of the same snapshot produce byte-identical markers under
// create-if-absent.
type FailedMarker struct {
	SchemaVersion        int    `json:"schema_version"`
	RunID                string `json:"run_id"`
	ParserVersion        string `json:"parser_version"`
	InventorySeq         int    `json:"inventory_seq"`
	Status               string `json:"status"`
	FailureClass         string `json:"failure_class"`
	Reason               string `json:"reason"`
	Attempts             int    `json:"attempts,omitempty"`
	AttributionConflicts int    `json:"attribution_conflicts,omitempty"`
	DroppedLines         int    `json:"dropped_lines,omitempty"`
	StrippedDimensions   int    `json:"stripped_dimensions,omitempty"`
	DuplicateUsageMerged int    `json:"duplicate_usage_merged,omitempty"`
}

// AttemptMarker is written at
// trajectories/v1/atif/project={p}/agent={a}/run={r}/attempt.p{pv}.s{seq}.n{attempt}.json
// for attempt-counted failures (timeouts, child crash/OOM/kill, budget breach).
// On the third attempt, a FailedMarker is also written (contract-v3 §F).
type AttemptMarker struct {
	SchemaVersion int    `json:"schema_version"`
	RunID         string `json:"run_id"`
	ParserVersion string `json:"parser_version"`
	InventorySeq  int    `json:"inventory_seq"`
	Attempt       int    `json:"attempt"`
	Status        string `json:"status"`
	FailureClass  string `json:"failure_class"`
	Reason        string `json:"reason"`
}

// SessionIndexEntry describes one session in a run's completion marker
// (contract-v3 §C, §E, amendment §0.2 item 7). For zero-step sessions,
// ATIFObject is nil (encoded as JSON null) and no ATIF object is written.
type SessionIndexEntry struct {
	SessionID          string  `json:"session_id"`
	NativeRelativePath string  `json:"native_relative_path"`
	IsSubagent         bool    `json:"is_subagent"`
	ParentSessionID    *string `json:"parent_session_id"`
	ATIFObject         *string `json:"atif_object"`
	StepCount          int     `json:"step_count"`
	NormalizeStatus    string  `json:"normalize_status"`
	ParseErrorCount    int     `json:"parse_error_count"`
	FirstError         string  `json:"first_error,omitempty"`
}

// SessionIndex is the per-release completion marker written last at
// trajectories/v1/atif/project={p}/agent={a}/run={r}/sessions.p{pv}.s{seq}.json
// (contract-v3 §C, §F). Its bytes depend strictly on the snapshot and
// parser_version (no converter_version or wall-clock fields).
type SessionIndex struct {
	SchemaVersion         int                 `json:"schema_version"`
	RunID                 string              `json:"run_id"`
	ParserVersion         string              `json:"parser_version"`
	InventorySeq          int                 `json:"inventory_seq"`
	ATIFSchemaVersion     string              `json:"atif_schema_version"`
	FileFormat            string              `json:"file_format"`
	Sessions              []SessionIndexEntry `json:"sessions"`
	AttributionConflicts  int                 `json:"attribution_conflicts"`
	AttributionIncomplete bool                `json:"attribution_incomplete"`
	DroppedLines          int                 `json:"dropped_lines,omitempty"`
	FirstDropError        string              `json:"first_drop_error,omitempty"`
	StrippedDimensions    int                 `json:"stripped_dimensions,omitempty"`
	DuplicateUsageMerged  int                 `json:"duplicate_usage_merged,omitempty"`
	ConvertedAt           string              `json:"converted_at"`
}

// GzipDeterministic compresses data with a fixed gzip header (zero mtime,
// empty name, OS=255) so identical inputs always produce byte-identical gzip
// output (contract-v3 §C).
func GzipDeterministic(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Time{}
	gz.Name = ""
	gz.Comment = ""
	gz.Extra = nil
	gz.OS = 255
	if _, err := gz.Write(data); err != nil {
		_ = gz.Close()
		return nil, fmt.Errorf("gzip write: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	return buf.Bytes(), nil
}

// StampUsageRecord encodes an enriched UsageRecord with authoritative run
// attribution dimensions, release metadata, and optional trajectory URI into a
// deterministic JSON line (sorted keys, missing v1 dimensions encoded as null).
func StampUsageRecord(
	rec telemetrycontract.UsageRecord,
	attr RunAttribution,
	releaseSeq int,
	chunkID string,
	rowOrdinal int64,
	trajectoryURI string,
) ([]byte, error) {
	// Convert the typed UsageRecord to a map so all fields share one canonical
	// sorted-key JSON encoding without duplicating struct tags.
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("marshal usage_record: %w", err)
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode usage_record map: %w", err)
	}

	StampUsageRecordMap(m, attr, releaseSeq, chunkID, rowOrdinal, trajectoryURI)

	encoded, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshal stamped usage_record: %w", err)
	}
	return encoded, nil
}

// StampUsageRecordMap drops any key from m that case-insensitively matches a
// reserved attribution or release-metadata field, then writes the canonical
// lowercase stamped values.
func StampUsageRecordMap(
	m map[string]any,
	attr RunAttribution,
	releaseSeq int,
	chunkID string,
	rowOrdinal int64,
	trajectoryURI string,
) {
	for k := range m {
		if _, reserved := reservedUsageRecordKeys[strings.ToLower(k)]; reserved {
			delete(m, k)
		}
	}
	stampAttributionMap(m, attr)
	m["release_seq"] = releaseSeq
	m["chunk_id"] = chunkID
	m["row_ordinal"] = rowOrdinal
	if trajectoryURI != "" {
		m["trajectory_gcs_uri"] = trajectoryURI
	} else {
		m["trajectory_gcs_uri"] = nil
	}
}

// ATIFV2ExtensionNamespace is the reverse-DNS extension namespace stamped onto
// ATIF-v2.0 trajectory records to carry authoritative Scion run attribution.
const ATIFV2ExtensionNamespace = "io.scion.trajectory"

// StampATIFV2Extensions returns a new ATIF-v2.0 extensions map preserving all
// non-reserved extension namespaces from existing while dropping any key that
// case-insensitively matches ATIFV2ExtensionNamespace ("io.scion.trajectory"),
// and sets ATIFV2ExtensionNamespace to the authoritative BuildATIFScionMeta map.
func StampATIFV2Extensions(existing map[string]map[string]any, attr RunAttribution, parserVersion string) map[string]map[string]any {
	out := make(map[string]map[string]any, len(existing)+1)
	for k, v := range existing {
		if strings.EqualFold(k, ATIFV2ExtensionNamespace) {
			continue
		}
		out[k] = v
	}
	out[ATIFV2ExtensionNamespace] = BuildATIFScionMeta(attr, parserVersion)
	return out
}

// StampATIFAgentExtra returns a new agent.extra map preserving non-reserved
// keys from existing while dropping every key that case-insensitively matches
// "scion", and sets "scion" to the authoritative BuildATIFScionMeta map.
func StampATIFAgentExtra(existing map[string]any, attr RunAttribution, parserVersion string) map[string]any {
	out := make(map[string]any, len(existing)+1)
	for k, v := range existing {
		if strings.EqualFold(k, "scion") {
			continue
		}
		out[k] = v
	}
	out["scion"] = BuildATIFScionMeta(attr, parserVersion)
	return out
}

// BuildATIFScionMeta builds the authoritative agent.extra.scion metadata map
// stamped onto ATIF trajectory roots (contract-v3 §C).
func BuildATIFScionMeta(attr RunAttribution, parserVersion string) map[string]any {
	m := make(map[string]any, 16)
	stampAttributionMap(m, attr)
	m["parser_version"] = parserVersion
	return m
}

func stampAttributionMap(m map[string]any, attr RunAttribution) {
	m["hub_id"] = attr.HubID
	m["origin_hub_id"] = attr.OriginHubID
	m["project_id"] = attr.ProjectID
	m["billing_user_id"] = nullableString(attr.BillingUserID)
	m["agent_id"] = attr.AgentID
	m["agent_slug"] = nullableString(attr.AgentSlug)
	m["parent_agent_id"] = nullableString(attr.ParentAgentID)
	m["run_id"] = attr.RunID
	m["launch_id"] = nullableString(attr.LaunchID)
	m["harness_config"] = attr.HarnessConfig
	m["harness_config_digest"] = nullableString(attr.HarnessConfigDigest)
	m["template"] = attr.Template
	m["template_digest"] = nullableString(attr.TemplateDigest)
	if attr.LabelsPresent {
		labels := attr.Labels
		if labels == nil {
			labels = []LabelKV{}
		}
		m["labels"] = labels
	} else {
		m["labels"] = nil
	}
}

func nullableString(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}
