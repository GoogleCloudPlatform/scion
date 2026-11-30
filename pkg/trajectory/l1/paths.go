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

// Package l1 provides shared Track 2 L1 object-path builders, manifest v1/v2
// attribution resolution, and deterministic stamping/encoding helpers for the
// standalone trajectory converter job.
package l1

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// SessionKey returns the deterministic 16-hex-character session key derived from
// native_relative_path: sha256(native_relative_path)[:16] (contract-v3 §C).
func SessionKey(nativeRelativePath string) string {
	sum := sha256.Sum256([]byte(nativeRelativePath))
	return hex.EncodeToString(sum[:])[:16]
}

// SessionKeyWithSessionID returns the disambiguated 16-hex-character session
// key for a session whose native_relative_path collides with an earlier
// ATIF-emitting session in the same run:
// sha256(native_relative_path + "\x00" + session_id)[:16] (contract-v3 §G).
func SessionKeyWithSessionID(nativeRelativePath, sessionID string) string {
	sum := sha256.Sum256([]byte(nativeRelativePath + "\x00" + sessionID))
	return hex.EncodeToString(sum[:])[:16]
}

// ChunkID returns the deterministic 26-hex-character chunk identifier derived
// from (run_id, parser_version, inventory_seq, ordinal) (contract-v3 §C).
func ChunkID(runID, parserVersion string, inventorySeq, ordinal int) string {
	full := telemetrycontract.LengthPrefixedHash(
		runID,
		parserVersion,
		strconv.Itoa(inventorySeq),
		strconv.Itoa(ordinal),
	)
	return full[:26]
}

// RawPrefix returns the storage prefix for raw trajectory segments under hubID,
// optionally narrowed to a single projectID.
func RawPrefix(hubID, projectID string) string {
	base := strings.TrimRight(hubID, "/")
	if projectID != "" {
		return fmt.Sprintf("%s/trajectories/v1/raw/project=%s/", base, projectID)
	}
	return fmt.Sprintf("%s/trajectories/v1/raw/", base)
}

// ATIFPrefix returns the storage prefix for ATIF trajectories and markers under
// hubID, optionally narrowed to a single projectID (contract-v3 §F).
func ATIFPrefix(hubID, projectID string) string {
	base := strings.TrimRight(hubID, "/")
	if projectID != "" {
		return fmt.Sprintf("%s/trajectories/v1/atif/project=%s/", base, projectID)
	}
	return fmt.Sprintf("%s/trajectories/v1/atif/", base)
}

// UsageRecordsObjectPath returns the canonical Tier A usage_records chunk path
// (contract-v3 §C):
//
//	{hub_id}/analytics/v1/usage_records/dt={dt}/project={p}/{agent}__{run}__p{pv}__s{seq}__{chunk_id}.jsonl.gz
func UsageRecordsObjectPath(hubID, dt, projectID, agentID, runID, parserVersion string, inventorySeq int, chunkID string) string {
	return fmt.Sprintf("%s/analytics/v1/usage_records/dt=%s/project=%s/%s__%s__p%s__s%d__%s.jsonl.gz",
		hubID, dt, projectID, agentID, runID, parserVersion, inventorySeq, chunkID)
}

// RunInventoryObjectPath returns the canonical Tier A run_inventory path
// (contract-v3 §C):
//
//	{hub_id}/analytics/v1/run_inventories/dt={dt}/project={p}/{agent}__{run}__p{pv}__s{seq}.inventory.json
func RunInventoryObjectPath(hubID, dt, projectID, agentID, runID, parserVersion string, inventorySeq int) string {
	return fmt.Sprintf("%s/analytics/v1/run_inventories/dt=%s/project=%s/%s__%s__p%s__s%d.inventory.json",
		hubID, dt, projectID, agentID, runID, parserVersion, inventorySeq)
}

// ATIFFileExtension derives the ATIF object filename suffix from fileFormat and
// contentEncoding (contract v1 D7: readers must not assume ".atif.json.gz").
func ATIFFileExtension(fileFormat, contentEncoding string) string {
	ext := fileFormat
	if ext == "" {
		ext = telemetrycontract.ATIFFileFormatJSON
	}
	if contentEncoding == telemetrycontract.TrajectoryContentEncodingGzip {
		ext += ".gz"
	}
	return ext
}

// ATIFObjectPath returns the canonical Tier B ATIF object path (contract-v3 §C):
//
//	{hub_id}/trajectories/v1/atif/project={p}/agent={a}/run={r}/{session_key}.p{pv}.s{seq}.atif.{ext}
func ATIFObjectPath(hubID, projectID, agentID, runID, sessionKey, parserVersion string, inventorySeq int, fileFormat, contentEncoding string) string {
	ext := ATIFFileExtension(fileFormat, contentEncoding)
	return fmt.Sprintf("%s/trajectories/v1/atif/project=%s/agent=%s/run=%s/%s.p%s.s%d.atif.%s",
		hubID, projectID, agentID, runID, sessionKey, parserVersion, inventorySeq, ext)
}

// CompletionMarkerObjectPath returns the canonical per-release completion
// marker / session index path (contract-v3 §C):
//
//	{hub_id}/trajectories/v1/atif/project={p}/agent={a}/run={r}/sessions.p{pv}.s{seq}.json
func CompletionMarkerObjectPath(hubID, projectID, agentID, runID, parserVersion string, inventorySeq int) string {
	return fmt.Sprintf("%s/trajectories/v1/atif/project=%s/agent=%s/run=%s/sessions.p%s.s%d.json",
		hubID, projectID, agentID, runID, parserVersion, inventorySeq)
}

// FailedMarkerObjectPath returns the canonical per-release negative
// (poison-persistence) marker path written when a run fails permanently or
// exhausts attempt-counted retries (contract-v3 §F):
//
//	{hub_id}/trajectories/v1/atif/project={p}/agent={a}/run={r}/failed.p{pv}.s{seq}.json
func FailedMarkerObjectPath(hubID, projectID, agentID, runID, parserVersion string, inventorySeq int) string {
	return fmt.Sprintf("%s/trajectories/v1/atif/project=%s/agent=%s/run=%s/failed.p%s.s%d.json",
		hubID, projectID, agentID, runID, parserVersion, inventorySeq)
}

// AttemptMarkerObjectPath returns the canonical per-attempt marker path written
// for attempt-counted failures (timeouts, child crash/OOM/kill, budget breach)
// under contract-v3 §F:
//
//	{hub_id}/trajectories/v1/atif/project={p}/agent={a}/run={r}/attempt.p{pv}.s{seq}.n{attempt}.json
func AttemptMarkerObjectPath(hubID, projectID, agentID, runID, parserVersion string, inventorySeq, attempt int) string {
	return fmt.Sprintf("%s/trajectories/v1/atif/project=%s/agent=%s/run=%s/attempt.p%s.s%d.n%d.json",
		hubID, projectID, agentID, runID, parserVersion, inventorySeq, attempt)
}
