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
	"path"
	"strings"
	"time"
)

// Track 2 raw trajectory segment wire limits and defaults (Tokenomics design §5.1, §5.2, §5.5).
const (
	// DefaultTrajectoryMaxSegmentRawBytes is the default maximum uncompressed
	// raw byte length of a single trajectory segment (16 MiB).
	DefaultTrajectoryMaxSegmentRawBytes int64 = 16 * 1024 * 1024

	// BrokerProxiedUploadMaxRawBytes is the maximum uncompressed raw byte length
	// a broker shipper should pack into one segment so that even incompressible
	// gzipped output stays within the Hub's worst-case deflate bound and the
	// 2 MiB HMAC signed-request body cap (apiclient.MaxSignedRequestBodyBytes)
	// enforced on Hub-proxied broker content PUTs (local storage and GCS without
	// signBlob).
	BrokerProxiedUploadMaxRawBytes int64 = 2_090_000

	// DefaultTrajectoryMaxRunRawBytes is the default maximum cumulative
	// charged bytes (MAX(raw, compressed) per segment) across all segments of
	// a single run (2 GiB).
	DefaultTrajectoryMaxRunRawBytes int64 = 2 * 1024 * 1024 * 1024

	// DefaultTrajectoryMaxRunSegments is the default maximum number of
	// trajectory_segments rows (committed + pending) allowed per run so
	// tiny segments cannot inflate the database.
	DefaultTrajectoryMaxRunSegments int64 = 100_000

	// DefaultTrajectoryUploadURLExpiry is the validity duration of signed or
	// Hub-proxied PUT upload URLs returned by segments:prepare.
	DefaultTrajectoryUploadURLExpiry = 10 * time.Minute

	// DefaultTrajectoryDownloadURLExpiry is the validity duration of short-lived
	// signed GET download URLs returned by segments/{segment_id}/download.
	DefaultTrajectoryDownloadURLExpiry = 5 * time.Minute

	// DefaultTrajectoryPrepareTTL is how long a pending prepared segment
	// remains commit-eligible before segments:commit returns 410 segment_expired.
	DefaultTrajectoryPrepareTTL = 15 * time.Minute

	// TrajectoryMaxRelativePathBytes is the maximum byte length of
	// native_relative_path.
	TrajectoryMaxRelativePathBytes = 1024

	// TrajectoryMaxHarnessVersionBytes is the maximum byte length of
	// harness_version on segments:prepare.
	TrajectoryMaxHarnessVersionBytes = 64

	// TrajectoryManifestSchemaVersionV1 is the P5-era manifest schema_version.
	TrajectoryManifestSchemaVersionV1 = "1"

	// TrajectoryManifestSchemaVersion is the current schema_version stamped
	// into Hub-authored .manifest.json sidecars.
	TrajectoryManifestSchemaVersion = "2"

	// DefaultTrajectorySnapshotMinInterval is the default minimum interval
	// between periodic snapshot/export captures of the same artifact.
	DefaultTrajectorySnapshotMinInterval = 5 * time.Minute
)

// Artifact kinds, snapshot methods, and encodings for raw trajectory segments.
const (
	TrajectoryArtifactKindJSONLAppend = "jsonl_append"
	TrajectoryArtifactKindSnapshot    = "snapshot"
	TrajectoryArtifactKindExport      = "export"

	TrajectorySnapshotMethodVacuumInto    = "vacuum_into"
	TrajectorySnapshotMethodAllowlistCopy = "allowlist_copy"
	TrajectorySnapshotMethodRawCopy       = "raw_copy"
	TrajectorySnapshotMethodRawCopyTar    = "raw_copy_tar"

	TrajectoryContentEncodingGzip = "gzip"
)

// Segment prepare/commit states and persisted status values.
const (
	TrajectorySegmentStateUploadRequired = "upload_required"
	TrajectorySegmentStateCommitted      = "committed"

	TrajectorySegmentStatusPending   = "pending"
	TrajectorySegmentStatusCommitted = "committed"

	TrajectoryNormalizeStatusPending = "pending"
)

// Effective capture policy values.
const (
	TrajectoryCapturePolicyFull         = "full"
	TrajectoryCapturePolicyMetadataOnly = "metadata_only"
	TrajectoryCapturePolicyOff          = "off"
)

// IsValidTrajectoryCapturePolicy reports whether policy is a valid Track 2
// trajectory capture policy value ("full", "metadata_only", or "off").
func IsValidTrajectoryCapturePolicy(policy string) bool {
	switch policy {
	case TrajectoryCapturePolicyFull,
		TrajectoryCapturePolicyMetadataOnly,
		TrajectoryCapturePolicyOff:
		return true
	default:
		return false
	}
}

// TrajectoryCapturePolicyStatus describes the effective Track 2 capture policy
// for a project or agent and whether the Hub opt-out lock enforces it.
type TrajectoryCapturePolicyStatus struct {
	Policy        string `json:"policy"`
	EnforcedByHub bool   `json:"enforced_by_hub"`
}

// Machine-readable error codes returned by the trajectory segment endpoints
// and trajectory policy enforcement.
const (
	TrajectoryErrInvalidSegment          = "invalid_segment"
	TrajectoryErrCaptureDisabled         = "capture_disabled"
	TrajectoryErrCaptureMetadataOnly     = "capture_metadata_only"
	TrajectoryErrCaptureOptOutDisallowed = "capture_opt_out_disallowed"
	TrajectoryErrSegmentConflict         = "segment_conflict"
	TrajectoryErrSegmentExpired          = "segment_expired"
	TrajectoryErrSegmentTooLarge         = "segment_too_large"
	TrajectoryErrRunCapExceeded          = "run_cap_exceeded"
	TrajectoryErrVerificationFailed      = "segment_verification_failed"
	TrajectoryErrObjectConflict          = "segment_object_conflict"
)

// Upload source provenance values for trajectory_segments.upload_source and
// Hub-authored segment manifests.
const (
	TrajectoryUploadSourceAgent         = "agent"
	TrajectoryUploadSourceBrokerHarvest = "broker_harvest"
)

// TrajectorySegmentsPrepareAgentPath returns the agent-authenticated prepare
// path: POST /api/v1/agents/{id}/trajectory/segments:prepare.
func TrajectorySegmentsPrepareAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/segments:prepare", url.PathEscape(agentID))
}

// TrajectorySegmentsCommitAgentPath returns the agent-authenticated commit
// path: POST /api/v1/agents/{id}/trajectory/segments:commit.
func TrajectorySegmentsCommitAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/segments:commit", url.PathEscape(agentID))
}

// TrajectorySegmentContentAgentPath returns the Hub-proxied upload/download
// content path for local storage (and non-signBlob fallback):
// PUT/GET /api/v1/agents/{id}/trajectory/segments/{segment_id}/content.
func TrajectorySegmentContentAgentPath(agentID, segmentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/segments/%s/content",
		url.PathEscape(agentID), url.PathEscape(segmentID))
}

// TrajectorySegmentsListAgentPath returns the user-facing list path:
// GET /api/v1/agents/{id}/trajectory/segments.
func TrajectorySegmentsListAgentPath(agentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/segments", url.PathEscape(agentID))
}

// TrajectorySegmentDownloadAgentPath returns the user-facing signed download
// path: GET /api/v1/agents/{id}/trajectory/segments/{segment_id}/download.
func TrajectorySegmentDownloadAgentPath(agentID, segmentID string) string {
	return fmt.Sprintf("/api/v1/agents/%s/trajectory/segments/%s/download",
		url.PathEscape(agentID), url.PathEscape(segmentID))
}

// TrajectorySegmentsPrepareBrokerPath returns the broker-authenticated prepare
// path: POST /api/v1/brokers/{bid}/agents/{id}/trajectory/segments:prepare.
func TrajectorySegmentsPrepareBrokerPath(brokerID, agentID string) string {
	return fmt.Sprintf("/api/v1/brokers/%s/agents/%s/trajectory/segments:prepare",
		url.PathEscape(brokerID), url.PathEscape(agentID))
}

// TrajectorySegmentsCommitBrokerPath returns the broker-authenticated commit
// path: POST /api/v1/brokers/{bid}/agents/{id}/trajectory/segments:commit.
func TrajectorySegmentsCommitBrokerPath(brokerID, agentID string) string {
	return fmt.Sprintf("/api/v1/brokers/%s/agents/%s/trajectory/segments:commit",
		url.PathEscape(brokerID), url.PathEscape(agentID))
}

// TrajectorySegmentContentBrokerPath returns the broker-authenticated
// Hub-proxied upload content path for local storage (and non-signBlob fallback):
// PUT /api/v1/brokers/{bid}/agents/{id}/trajectory/segments/{segment_id}/content.
func TrajectorySegmentContentBrokerPath(brokerID, agentID, segmentID string) string {
	return fmt.Sprintf("/api/v1/brokers/%s/agents/%s/trajectory/segments/%s/content",
		url.PathEscape(brokerID), url.PathEscape(agentID), url.PathEscape(segmentID))
}

// TrajectoryRawObjectPath returns the Hub-chosen canonical storage object path
// for a raw trajectory segment:
//
//	{hub_id}/trajectories/v1/raw/project={project_id}/agent={agent_id}/run={run_id}/{harness}/{native_relative_path}/g{generation}-{byte_start:016d}.seg.gz
func TrajectoryRawObjectPath(hubID, projectID, agentID, runID, harness, nativeRelativePath string, generation int, byteStart int64) string {
	return fmt.Sprintf("%s/trajectories/v1/raw/project=%s/agent=%s/run=%s/%s/%s/g%d-%016d.seg.gz",
		hubID, projectID, agentID, runID, harness, nativeRelativePath, generation, byteStart)
}

// TrajectoryRawManifestPath returns the sidecar manifest path for an objectPath.
func TrajectoryRawManifestPath(objectPath string) string {
	return objectPath + ".manifest.json"
}

// ValidateTrajectoryRelativePath validates native_relative_path for a given
// harness per the wire contract:
//   - non-empty, <= 1024 bytes
//   - no leading/trailing slash (relative path), no empty segments ("//"), no "." or ".." elements
//   - no backslashes, no NUL or ASCII control characters (< 0x20 or 0x7f)
//   - must match an allow-listed rule (root, suffix, and optional path pattern)
func ValidateTrajectoryRelativePath(harness, relPath string) error {
	_, err := MatchTrajectoryArtifactRule(harness, relPath)
	return err
}

// MatchTrajectoryArtifactRule validates native_relative_path for harness and
// returns the matching TrajectoryArtifactRule from the harness registry.
func MatchTrajectoryArtifactRule(harness, relPath string) (TrajectoryArtifactRule, error) {
	if relPath == "" {
		return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path is required")
	}
	if len(relPath) > TrajectoryMaxRelativePathBytes {
		return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path exceeds maximum length of %d bytes", TrajectoryMaxRelativePathBytes)
	}
	if strings.HasPrefix(relPath, "/") || strings.HasSuffix(relPath, "/") {
		return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path must be a relative path without leading or trailing slash")
	}
	if strings.ContainsRune(relPath, '\\') {
		return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path must not contain backslashes")
	}
	for i := 0; i < len(relPath); i++ {
		b := relPath[i]
		if b < 0x20 || b == 0x7f {
			return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path contains invalid control character")
		}
	}
	for _, elem := range strings.Split(relPath, "/") {
		if elem == "" || elem == "." || elem == ".." {
			return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path contains invalid path element %q", elem)
		}
		if strings.HasSuffix(elem, ".seg.gz") || strings.HasSuffix(elem, ".manifest.json") {
			return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path element %q must not end with .seg.gz or .manifest.json", elem)
		}
	}

	spec, ok := HarnessTrajectorySpecFor(harness)
	if !ok {
		return TrajectoryArtifactRule{}, fmt.Errorf("unsupported trajectory harness %q", harness)
	}
	for _, rule := range spec.Rules {
		root := strings.Trim(rule.Root, "/")
		if root == "" {
			continue
		}
		prefix := root + "/"
		if !strings.HasPrefix(relPath, prefix) {
			continue
		}
		if rule.Suffix != "" && !strings.HasSuffix(relPath, rule.Suffix) {
			continue
		}
		rest := strings.TrimPrefix(relPath, prefix)
		if rule.Suffix != "" && rest == rule.Suffix {
			return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path for %s must name a session file", harness)
		}
		if rule.PathPattern != "" {
			matched, err := path.Match(rule.PathPattern, rest)
			if err != nil || !matched {
				continue
			}
		}
		return rule, nil
	}
	return TrajectoryArtifactRule{}, fmt.Errorf("native_relative_path %q does not match any allow-listed root for harness %q", relPath, harness)
}

// ValidateTrajectoryHarnessVersion validates the optional harness_version
// field on segments:prepare (empty is valid; otherwise <= 64 bytes of
// [A-Za-z0-9._+-]).
func ValidateTrajectoryHarnessVersion(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > TrajectoryMaxHarnessVersionBytes {
		return fmt.Errorf("harness_version exceeds maximum length of %d bytes", TrajectoryMaxHarnessVersionBytes)
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		isAlpha := (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
		isDigit := b >= '0' && b <= '9'
		if !isAlpha && !isDigit && b != '.' && b != '_' && b != '+' && b != '-' {
			return fmt.Errorf("harness_version contains invalid character %q", b)
		}
	}
	return nil
}

// TrajectorySegmentPrepareRequest is the wire payload for
// POST /api/v1/agents/{id}/trajectory/segments:prepare and
// POST /api/v1/brokers/{bid}/agents/{id}/trajectory/segments:prepare.
//
// RunID is required on the broker-authenticated prepare route (where there is
// no agent JWT run claim) and ignored on the agent-authenticated route.
// HarnessVersion is the optional detected harness version (<= 64 chars,
// [A-Za-z0-9._+-]), persisted first-writer-wins into run_attribution.harness_build.
type TrajectorySegmentPrepareRequest struct {
	RunID              string `json:"run_id,omitempty"`
	HarnessVersion     string `json:"harness_version,omitempty"`
	Harness            string `json:"harness"`
	NativeRelativePath string `json:"native_relative_path"`
	ArtifactKind       string `json:"artifact_kind"`
	Generation         int    `json:"generation"`
	ByteStart          int64  `json:"byte_start"`
	ByteEnd            int64  `json:"byte_end"`
	RawSHA256          string `json:"raw_sha256"`
	CompressedSize     int64  `json:"compressed_size"`
	CompressedSHA256   string `json:"compressed_sha256"`
	ContentEncoding    string `json:"content_encoding"`
	IncompleteTail     bool   `json:"incomplete_tail"`
	SessionID          string `json:"session_id,omitempty"`
	OriginHubID        string `json:"origin_hub_id,omitempty"`
	ArtifactSize       *int64 `json:"artifact_size,omitempty"`
	ArtifactSHA256     string `json:"artifact_sha256,omitempty"`
	SnapshotMethod     string `json:"snapshot_method,omitempty"`
}

// TrajectorySegmentUploadInstruction describes how the client must PUT the
// compressed segment bytes.
type TrajectorySegmentUploadInstruction struct {
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers,omitempty"`
	ExpiresAt string            `json:"expires_at"`
}

// TrajectorySegmentPrepareResponse is returned by
// POST /api/v1/agents/{id}/trajectory/segments:prepare.
type TrajectorySegmentPrepareResponse struct {
	SegmentID  string                              `json:"segment_id"`
	State      string                              `json:"state"`
	ObjectPath string                              `json:"object_path"`
	Upload     *TrajectorySegmentUploadInstruction `json:"upload,omitempty"`
}

// TrajectorySegmentCommitRequest is the wire payload for
// POST /api/v1/agents/{id}/trajectory/segments:commit.
type TrajectorySegmentCommitRequest struct {
	SegmentID string `json:"segment_id"`
}

// TrajectorySegmentCommitResponse is returned by
// POST /api/v1/agents/{id}/trajectory/segments:commit.
type TrajectorySegmentCommitResponse struct {
	State        string `json:"state"`
	SegmentID    string `json:"segment_id"`
	ManifestPath string `json:"manifest_path"`
}

// TrajectorySegmentManifest is the Hub-authored immutable sidecar written at
// <object_path>.manifest.json during segments:commit.
//
// Schema version "2" adds optional attribution fields (launch_id, agent_slug,
// parent_agent_id, harness_config_digest, template_digest, labels_at_launch,
// harness_version) with omitempty so v1 manifests unmarshal cleanly into this
// struct without losing or altering v1 fields.
type TrajectorySegmentManifest struct {
	SchemaVersion       string            `json:"schema_version"`
	HubID               string            `json:"hub_id"`
	OriginHubID         string            `json:"origin_hub_id,omitempty"`
	ProjectID           string            `json:"project_id"`
	AgentID             string            `json:"agent_id"`
	AgentSlug           string            `json:"agent_slug,omitempty"`
	ParentAgentID       string            `json:"parent_agent_id,omitempty"`
	RunID               string            `json:"run_id"`
	LaunchID            string            `json:"launch_id,omitempty"`
	Harness             string            `json:"harness"`
	HarnessConfig       string            `json:"harness_config,omitempty"`
	HarnessConfigDigest string            `json:"harness_config_digest,omitempty"`
	HarnessVersion      string            `json:"harness_version,omitempty"`
	Template            string            `json:"template,omitempty"`
	TemplateDigest      string            `json:"template_digest,omitempty"`
	LabelsAtLaunch      map[string]string `json:"labels_at_launch,omitempty"`
	BillingUserID       *string           `json:"billing_user_id,omitempty"`
	NativeRelativePath  string            `json:"native_relative_path"`
	ArtifactKind        string            `json:"artifact_kind"`
	Generation          int               `json:"generation"`
	ByteStart           int64             `json:"byte_start"`
	ByteEnd             int64             `json:"byte_end"`
	RawSHA256           string            `json:"raw_sha256"`
	CompressedSize      int64             `json:"compressed_size"`
	CompressedSHA256    string            `json:"compressed_sha256"`
	ContentEncoding     string            `json:"content_encoding"`
	IncompleteTail      bool              `json:"incomplete_tail"`
	SessionID           string            `json:"session_id,omitempty"`
	ArtifactSize        *int64            `json:"artifact_size,omitempty"`
	ArtifactSHA256      string            `json:"artifact_sha256,omitempty"`
	SnapshotMethod      string            `json:"snapshot_method,omitempty"`
	UploadSource        string            `json:"upload_source,omitempty"`
	ObjectPath          string            `json:"object_path"`
	CommittedAt         string            `json:"committed_at"`
	// ManifestDigest is the lowercase hex SHA-256 of the JSON encoding of this
	// struct with ManifestDigest set to "" (so "manifest_digest":"" is present).
	// Verifiers must blank the field rather than omitting it.
	ManifestDigest string `json:"manifest_digest"`
}

// TrajectorySegmentSummary is the metadata-only representation of a committed
// raw trajectory segment returned by GET /api/v1/agents/{id}/trajectory/segments.
type TrajectorySegmentSummary struct {
	SegmentID          string `json:"segment_id"`
	RunID              string `json:"run_id"`
	Harness            string `json:"harness"`
	NativeRelativePath string `json:"native_relative_path"`
	ArtifactKind       string `json:"artifact_kind"`
	Generation         int    `json:"generation"`
	ByteStart          int64  `json:"byte_start"`
	ByteEnd            int64  `json:"byte_end"`
	RawSize            int64  `json:"raw_size"`
	CompressedSize     int64  `json:"compressed_size"`
	RawSHA256          string `json:"raw_sha256"`
	CompressedSHA256   string `json:"compressed_sha256"`
	IncompleteTail     bool   `json:"incomplete_tail"`
	SessionID          string `json:"session_id,omitempty"`
	ArtifactSize       *int64 `json:"artifact_size,omitempty"`
	ArtifactSHA256     string `json:"artifact_sha256,omitempty"`
	SnapshotMethod     string `json:"snapshot_method,omitempty"`
	CommittedAt        string `json:"committed_at,omitempty"`
}

// TrajectorySegmentsListResponse is returned by
// GET /api/v1/agents/{id}/trajectory/segments.
type TrajectorySegmentsListResponse struct {
	AgentID    string                     `json:"agent_id"`
	ProjectID  string                     `json:"project_id"`
	Segments   []TrajectorySegmentSummary `json:"segments"`
	NextCursor string                     `json:"next_cursor,omitempty"`
}

// TrajectorySegmentDownloadLink describes a short-lived signed GET URL for a
// trajectory object (segment or manifest).
type TrajectorySegmentDownloadLink struct {
	ObjectPath  string `json:"object_path"`
	URL         string `json:"url"`
	Method      string `json:"method"`
	ExpiresAt   string `json:"expires_at"`
	ContentType string `json:"content_type"`
}

// TrajectorySegmentDownloadResponse is returned by
// GET /api/v1/agents/{id}/trajectory/segments/{segment_id}/download.
type TrajectorySegmentDownloadResponse struct {
	SegmentID        string                         `json:"segment_id"`
	ObjectPath       string                         `json:"object_path"`
	URL              string                         `json:"url"`
	Method           string                         `json:"method"`
	ExpiresAt        string                         `json:"expires_at"`
	ContentType      string                         `json:"content_type"`
	CompressedSize   int64                          `json:"compressed_size"`
	RawSHA256        string                         `json:"raw_sha256"`
	CompressedSHA256 string                         `json:"compressed_sha256"`
	Manifest         *TrajectorySegmentDownloadLink `json:"manifest,omitempty"`
}
