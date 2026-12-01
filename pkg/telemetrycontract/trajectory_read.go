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
	"fmt"
	"net/url"
	"strings"
)

// Run-level Track 2 ATIF conversion status values returned by the trajectory
// read API (P7.6).
const (
	TrajectoryConversionStatusConverted   = "converted"
	TrajectoryConversionStatusParseFailed = "parse_failed"
	TrajectoryConversionStatusPending     = "pending"
	TrajectoryConversionStatusNoConverter = "no_converter"
	TrajectoryConversionStatusUnknown     = "unknown"

	// MaxTrajectoryPathIDBytes caps run_id and session_id path segments on the
	// trajectory read API.
	MaxTrajectoryPathIDBytes = 256
)

// ValidateTrajectoryPathID checks that a run_id or session_id URL parameter is
// a safe single path segment (non-empty, <= 256 bytes, no slashes, backslashes,
// traversal elements, NUL, or ASCII control characters).
func ValidateTrajectoryPathID(label, id string) error {
	if id == "" {
		return fmt.Errorf("%s is required", label)
	}
	if len(id) > MaxTrajectoryPathIDBytes {
		return fmt.Errorf("%s exceeds maximum length of %d bytes", label, MaxTrajectoryPathIDBytes)
	}
	if id == "." || id == ".." {
		return fmt.Errorf("%s contains invalid path element %q", label, id)
	}
	if strings.ContainsAny(id, "/\\") {
		return fmt.Errorf("%s must not contain path separators", label)
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("%s contains invalid control character", label)
		}
	}
	return nil
}

// TrajectoryRunsListAgentPath returns the user-facing list-runs path:
// GET /api/v1/agents/{id}/trajectory/runs.
func TrajectoryRunsListAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/runs", url.PathEscape(agentID))
}

// TrajectoryRunSessionsListAgentPath returns the user-facing list-sessions path:
// GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions.
func TrajectoryRunSessionsListAgentPath(agentID, runID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/runs/%s/sessions",
		url.PathEscape(agentID), url.PathEscape(runID))
}

// TrajectorySessionATIFDownloadAgentPath returns the user-facing signed ATIF
// download path:
// GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download.
func TrajectorySessionATIFDownloadAgentPath(agentID, runID, sessionID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/runs/%s/sessions/%s/download",
		url.PathEscape(agentID), url.PathEscape(runID), url.PathEscape(sessionID))
}

// TrajectorySessionATIFContentAgentPath returns the Hub-proxied HMAC capability
// GET path for an ATIF object:
// GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/content.
func TrajectorySessionATIFContentAgentPath(agentID, runID, sessionID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/runs/%s/sessions/%s/content",
		url.PathEscape(agentID), url.PathEscape(runID), url.PathEscape(sessionID))
}

// TrajectoryRunSummary describes one run of an agent on
// GET /api/v1/agents/{id}/trajectory/runs.
type TrajectoryRunSummary struct {
	RunID            string `json:"run_id"`
	Harness          string `json:"harness,omitempty"`
	ConversionStatus string `json:"conversion_status"`
	ParserVersion    string `json:"parser_version,omitempty"`
	InventorySeq     int    `json:"inventory_seq,omitempty"`
	SegmentCount     int64  `json:"segment_count"`
	RawBytes         int64  `json:"raw_bytes"`
	LastCommittedAt  string `json:"last_committed_at,omitempty"`
}

// TrajectoryRunsListResponse is returned by
// GET /api/v1/agents/{id}/trajectory/runs.
type TrajectoryRunsListResponse struct {
	AgentID    string                 `json:"agent_id"`
	ProjectID  string                 `json:"project_id"`
	Runs       []TrajectoryRunSummary `json:"runs"`
	NextCursor string                 `json:"next_cursor,omitempty"`
	Truncated  bool                   `json:"truncated,omitempty"`
}

// TrajectorySessionSummary describes one converted session in a run's latest
// complete session index on GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions.
type TrajectorySessionSummary struct {
	SessionID          string  `json:"session_id"`
	NativeRelativePath string  `json:"native_relative_path"`
	IsSubagent         bool    `json:"is_subagent"`
	ParentSessionID    *string `json:"parent_session_id"`
	StepCount          int     `json:"step_count"`
	NormalizeStatus    string  `json:"normalize_status"`
	ParseErrorCount    int     `json:"parse_error_count"`
	FirstError         string  `json:"first_error,omitempty"`
	HasATIF            bool    `json:"has_atif"`
	ParserVersion      string  `json:"parser_version"`
	InventorySeq       int     `json:"inventory_seq"`
	ATIFSchemaVersion  string  `json:"atif_schema_version"`
	FileFormat         string  `json:"file_format"`
}

// TrajectoryRunSessionsResponse is returned by
// GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions.
type TrajectoryRunSessionsResponse struct {
	AgentID               string                     `json:"agent_id"`
	ProjectID             string                     `json:"project_id"`
	RunID                 string                     `json:"run_id"`
	Harness               string                     `json:"harness,omitempty"`
	ConversionStatus      string                     `json:"conversion_status"`
	ParserVersion         string                     `json:"parser_version,omitempty"`
	InventorySeq          int                        `json:"inventory_seq,omitempty"`
	ATIFSchemaVersion     string                     `json:"atif_schema_version,omitempty"`
	FileFormat            string                     `json:"file_format,omitempty"`
	ConvertedAt           string                     `json:"converted_at,omitempty"`
	AttributionConflicts  int                        `json:"attribution_conflicts,omitempty"`
	AttributionIncomplete bool                       `json:"attribution_incomplete,omitempty"`
	FailureReason         string                     `json:"failure_reason,omitempty"`
	Sessions              []TrajectorySessionSummary `json:"sessions"`
	NextCursor            string                     `json:"next_cursor,omitempty"`
}

// TrajectorySessionATIFDownloadResponse is returned by
// GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download.
type TrajectorySessionATIFDownloadResponse struct {
	AgentID           string `json:"agent_id"`
	RunID             string `json:"run_id"`
	SessionID         string `json:"session_id"`
	ParserVersion     string `json:"parser_version"`
	InventorySeq      int    `json:"inventory_seq"`
	ATIFSchemaVersion string `json:"atif_schema_version"`
	FileFormat        string `json:"file_format"`
	ContentEncoding   string `json:"content_encoding"`
	URL               string `json:"url"`
	Method            string `json:"method"`
	ExpiresAt         string `json:"expires_at"`
	ContentType       string `json:"content_type"`
}
