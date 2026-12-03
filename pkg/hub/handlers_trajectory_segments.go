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

package hub

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

const (
	// trajectorySegmentRequestMaxBody bounds JSON request bodies for
	// segments:prepare and segments:commit.
	trajectorySegmentRequestMaxBody = 64 * 1024

	// trajectoryUploadSigDomain and trajectoryUploadSigDomainV2 domain-separate
	// Hub-proxied trajectory upload HMAC capability URLs from skill download
	// URLs even though both use s.downloadKeys.
	trajectoryUploadSigDomain   = "trajectory-segment-upload"
	trajectoryUploadSigDomainV2 = "trajectory-segment-upload-v2"

	trajectoryUploadURLMaxClockSkew = time.Minute

	trajectoryContentTypeGzip = "application/gzip"

	// trajectoryMetadataFieldMaxLen bounds client-supplied provenance/metadata
	// fields (session_id, origin_hub_id) persisted into the DB row and manifest.
	trajectoryMetadataFieldMaxLen = 256
)

var (
	errTrajectoryUploadSizeMismatch = errors.New("uploaded size does not match expected compressed_size")
	errTrajectoryUploadHashMismatch = errors.New("uploaded compressed_sha256 does not match prepared segment")
	errTrajectoryObjectNotFound     = errors.New("segment object not found")
	errTrajectoryObjectConflict     = errors.New("segment object content mismatch")
)

func (s *Server) maxTrajectorySegmentRawBytes() int64 {
	if s.trajectoryMaxSegmentRawBytes > 0 {
		return s.trajectoryMaxSegmentRawBytes
	}
	return telemetrycontract.DefaultTrajectoryMaxSegmentRawBytes
}

func (s *Server) maxTrajectoryRunRawBytes() int64 {
	if s.trajectoryMaxRunRawBytes > 0 {
		return s.trajectoryMaxRunRawBytes
	}
	return telemetrycontract.DefaultTrajectoryMaxRunRawBytes
}

func (s *Server) maxTrajectoryRunSegments() int64 {
	if s.trajectoryMaxRunSegments > 0 {
		return s.trajectoryMaxRunSegments
	}
	return telemetrycontract.DefaultTrajectoryMaxRunSegments
}

// maxTrajectoryCompressedSizeForRaw returns a generous deflate/gzip worst-case
// upper bound for compressed_size given rawSize. RFC 1951 stored blocks add 5
// bytes per 65,535 bytes (~0.008%) plus 18 bytes of RFC 1952 gzip framing;
// rawSize + rawSize/1000 + 1024 leaves comfortable headroom for standard gzip
// output at every size while rejecting padded or arbitrary multi-MiB blobs
// attached to tiny raw ranges.
func maxTrajectoryCompressedSizeForRaw(rawSize int64) int64 {
	return rawSize + rawSize/1000 + 1024
}

func (s *Server) trajectoryPrepareTTLDuration() time.Duration {
	if s.trajectoryPrepareTTL > 0 {
		return s.trajectoryPrepareTTL
	}
	return telemetrycontract.DefaultTrajectoryPrepareTTL
}

func (s *Server) trajectoryUploadURLTTLDuration() time.Duration {
	if s.trajectoryUploadURLExpiry > 0 {
		return s.trajectoryUploadURLExpiry
	}
	return telemetrycontract.DefaultTrajectoryUploadURLExpiry
}

// trajectoryAllowProjectOptOut reports whether projects are permitted to lower
// telemetry.trajectory.capture below "full". Defaults to true when unset or
// when experiment tokenomics.trajectory_capture is off. Single reader across
// the Hub.
func (s *Server) trajectoryAllowProjectOptOut() bool {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		return true
	}
	s.mu.RLock()
	allow := s.config.TrajectoryAllowProjectOptOut
	s.mu.RUnlock()
	if allow == nil {
		return true
	}
	return *allow
}

// writeTrajectoryCaptureExperimentDisabled writes the 412 experiment_disabled
// refusal when saving a trajectory capture policy setting while experiment
// tokenomics.trajectory_capture is off.
func writeTrajectoryCaptureExperimentDisabled(w http.ResponseWriter, field string) {
	writeError(w, http.StatusPreconditionFailed, ErrCodeExperimentDisabled,
		field+" is not enabled on this Hub (experiment "+experiments.TokenomicsTrajectoryCapture+" is off)",
		map[string]interface{}{
			"experiment": experiments.TokenomicsTrajectoryCapture,
			"field":      field,
		})
}

// resolveTrajectoryCapturePolicy resolves the effective Track 2 capture policy
// for project along with whether it is enforced by the Hub opt-out lock.
//
// Precedence:
//  1. When the Hub opt-out lock is active (telemetry.trajectory.allow_project_opt_out == false),
//     the effective policy is always "full" with EnforcedByHub = true, regardless
//     of any stored project setting.
//  2. Otherwise, if the project has a valid stored projectSettingTrajectoryCapture
//     annotation ("full", "metadata_only", or "off"), that policy is effective
//     with EnforcedByHub = false.
//  3. Otherwise (unset or invalid), the effective policy defaults to "full"
//     with EnforcedByHub = false.
func (s *Server) resolveTrajectoryCapturePolicy(_ context.Context, project *store.Project) telemetrycontract.TrajectoryCapturePolicyStatus {
	var annotation string
	if project != nil && project.Annotations != nil {
		annotation = project.Annotations[projectSettingTrajectoryCapture]
	}
	return telemetrycontract.ResolveTrajectoryCapturePolicy(s.trajectoryAllowProjectOptOut(), annotation)
}

// effectiveTrajectoryCapturePolicy returns the effective Track 2 capture policy
// for project ("full", "metadata_only", or "off").
func (s *Server) effectiveTrajectoryCapturePolicy(ctx context.Context, project *store.Project) string {
	if s.trajectoryCapturePolicyOverride != nil {
		return s.trajectoryCapturePolicyOverride(ctx, project)
	}
	return s.resolveTrajectoryCapturePolicy(ctx, project).Policy
}

// isValidHexSHA256 reports whether s is a 64-character lowercase hex SHA-256 digest.
func isValidHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func computeTrajectoryUploadHMAC(key []byte, agentID, segmentID string, compressedSize int64, compressedSHA256 string, exp int64) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(trajectoryUploadSigDomain + "\n" + agentID + "\n" + segmentID + "\n" +
		strconv.FormatInt(compressedSize, 10) + "\n" + compressedSHA256 + "\n" + strconv.FormatInt(exp, 10)))
	return mac.Sum(nil)
}

func computeTrajectoryUploadHMACv2(key []byte, kid, agentID, segmentID string, compressedSize int64, compressedSHA256 string, exp int64) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(trajectoryUploadSigDomainV2 + "\n" + kid + "\n" + agentID + "\n" + segmentID + "\n" +
		strconv.FormatInt(compressedSize, 10) + "\n" + compressedSHA256 + "\n" + strconv.FormatInt(exp, 10)))
	return mac.Sum(nil)
}

// signTrajectoryUploadURL builds the HMAC capability query string for
// PUT /api/v1/agents/{id}/trajectory/segments/{segment_id}/content.
func (s *Server) signTrajectoryUploadURL(agentID, segmentID string, compressedSize int64, compressedSHA256 string, expiry time.Time) (string, error) {
	if !s.downloadKeys.configured() {
		return "", errors.New("capability signing key is not configured")
	}
	key, versioned, err := s.downloadKeys.issue()
	if err != nil {
		return "", fmt.Errorf("issue capability signing key: %w", err)
	}
	exp := expiry.Unix()
	expPart := skillFileExpParam + "=" + strconv.FormatInt(exp, 10) + "&"
	if versioned {
		sig := base64.RawURLEncoding.EncodeToString(
			computeTrajectoryUploadHMACv2(key.Bytes(), key.ID, agentID, segmentID, compressedSize, compressedSHA256, exp))
		return skillFileVersionParam + "=" + skillFileVersion2 + "&" +
			skillFileKeyIDParam + "=" + url.QueryEscape(key.ID) + "&" +
			expPart + skillFileSigParam + "=" + url.QueryEscape(sig), nil
	}
	sig := base64.RawURLEncoding.EncodeToString(
		computeTrajectoryUploadHMAC(key.Bytes(), agentID, segmentID, compressedSize, compressedSHA256, exp))
	return expPart + skillFileSigParam + "=" + url.QueryEscape(sig), nil
}

// verifyTrajectoryUploadSignature validates the capability query parameters on
// PUT /api/v1/agents/{id}/trajectory/segments/{segment_id}/content.
func (s *Server) verifyTrajectoryUploadSignature(r *http.Request, agentID, segmentID string, compressedSize int64, compressedSHA256 string, now time.Time) bool {
	if !s.downloadKeys.configured() {
		return false
	}
	q := r.URL.Query()
	if len(q[skillFileSigParam]) != 1 || len(q[skillFileExpParam]) != 1 {
		return false
	}
	kv, hasKV := q[skillFileVersionParam]
	kids, hasKid := q[skillFileKeyIDParam]
	kid := ""
	switch {
	case !hasKV && !hasKid:
	case len(kv) == 1 && len(kids) == 1 && kv[0] == skillFileVersion2 && capabilityKeyIDPattern.MatchString(kids[0]):
		kid = kids[0]
	default:
		return false
	}
	expStr := q.Get(skillFileExpParam)
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || strconv.FormatInt(exp, 10) != expStr {
		return false
	}
	nowUnix := now.Unix()
	if nowUnix > exp {
		return false
	}
	maxTTL := s.trajectoryUploadURLTTLDuration() + trajectoryUploadURLMaxClockSkew
	if exp > nowUnix+int64(maxTTL/time.Second) {
		return false
	}
	got, err := base64.RawURLEncoding.Strict().DecodeString(q.Get(skillFileSigParam))
	if err != nil {
		return false
	}
	for _, k := range s.downloadKeys.candidates(kid) {
		var want []byte
		if kid == "" {
			want = computeTrajectoryUploadHMAC(k.Bytes(), agentID, segmentID, compressedSize, compressedSHA256, exp)
		} else {
			want = computeTrajectoryUploadHMACv2(k.Bytes(), kid, agentID, segmentID, compressedSize, compressedSHA256, exp)
		}
		if hmac.Equal(got, want) {
			return true
		}
	}
	return false
}

// resolveTrajectoryRunAttribution resolves the Hub-frozen run_attribution row
// for the agent's run (claim from agent JWT, falling back to agent.RunID),
// lazily creating it for the live agent's current run_id just like usage ingest.
func (s *Server) resolveTrajectoryRunAttribution(ctx context.Context, agent *store.Agent, tokenRunID string) (*store.RunAttribution, error) {
	runID := strings.TrimSpace(tokenRunID)
	if runID == "" && agent != nil {
		runID = strings.TrimSpace(agent.RunID)
	}
	if runID == "" {
		return nil, store.ErrNotFound
	}
	attr, err := s.store.GetRunAttribution(ctx, runID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if attr == nil && agent != nil && agent.DeletedAt.IsZero() && agent.RunID != "" && runID == agent.RunID {
		attr, err = s.store.EnsureRunAttributionForAgent(ctx, agent.ID, runID, s.usageLedgerHubID())
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	if attr == nil {
		return nil, store.ErrNotFound
	}
	if attr.AgentID != agent.ID {
		return nil, store.ErrNotFound
	}
	return attr, nil
}

// authenticateBrokerTrajectoryAgent validates experiment gating, broker HMAC
// identity matching {bid}, agent existence (including mid-delete and
// soft-deleted agents), and owning broker match (agent.RuntimeBrokerID == {bid})
// per P6.1 contract §2–§3.
func (s *Server) authenticateBrokerTrajectoryAgent(w http.ResponseWriter, r *http.Request, allowedMethod, brokerID, agentID string) (*store.Agent, bool) {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		NotFound(w, "route")
		return nil, false
	}
	if r.Method != allowedMethod {
		MethodNotAllowed(w, allowedMethod)
		return nil, false
	}

	ctx := r.Context()
	brokerIdent := GetBrokerIdentityFromContext(ctx)
	if brokerIdent == nil {
		Unauthorized(w)
		return nil, false
	}
	if brokerIdent.BrokerID() != brokerID {
		Forbidden(w)
		return nil, false
	}

	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return nil, false
	}
	if agent == nil {
		NotFound(w, "Agent")
		return nil, false
	}
	if agent.RuntimeBrokerID != brokerID {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Broker does not own target agent", nil)
		return nil, false
	}
	return agent, true
}

// handleAgentTrajectorySegmentsPrepare serves
// POST /api/v1/agents/{id}/trajectory/segments:prepare.
func (s *Server) handleAgentTrajectorySegmentsPrepare(w http.ResponseWriter, r *http.Request, id string) {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent == nil {
		Unauthorized(w)
		return
	}
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Agents can only prepare their own trajectory segments", nil)
		return
	}
	if s.agentStandingForbidden(ctx, w, id) {
		return
	}

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent == nil {
		NotFound(w, "Agent")
		return
	}

	s.prepareTrajectorySegmentCore(w, r, agent, trajectoryPrepareCaller{
		uploadSource: telemetrycontract.TrajectoryUploadSourceAgent,
		tokenRunID:   presentedAgentTokenRunID(ctx),
	})
}

// handleBrokerTrajectorySegmentsPrepare serves
// POST /api/v1/brokers/{bid}/agents/{id}/trajectory/segments:prepare.
func (s *Server) handleBrokerTrajectorySegmentsPrepare(w http.ResponseWriter, r *http.Request, brokerID, agentID string) {
	agent, ok := s.authenticateBrokerTrajectoryAgent(w, r, http.MethodPost, brokerID, agentID)
	if !ok {
		return
	}
	s.prepareTrajectorySegmentCore(w, r, agent, trajectoryPrepareCaller{
		brokerID:     brokerID,
		uploadSource: telemetrycontract.TrajectoryUploadSourceBrokerHarvest,
	})
}

type trajectoryPrepareCaller struct {
	brokerID     string
	uploadSource string
	tokenRunID   string
}

func (s *Server) prepareTrajectorySegmentCore(w http.ResponseWriter, r *http.Request, agent *store.Agent, caller trajectoryPrepareCaller) {
	ctx := r.Context()
	id := agent.ID

	project, err := s.store.GetProject(ctx, agent.ProjectID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	}

	switch s.effectiveTrajectoryCapturePolicy(ctx, project) {
	case telemetrycontract.TrajectoryCapturePolicyOff:
		writeError(w, http.StatusForbidden, telemetrycontract.TrajectoryErrCaptureDisabled,
			"Trajectory capture is disabled by policy", nil)
		return
	case telemetrycontract.TrajectoryCapturePolicyMetadataOnly:
		writeError(w, http.StatusForbidden, telemetrycontract.TrajectoryErrCaptureMetadataOnly,
			"Trajectory capture is restricted to metadata only", nil)
		return
	case telemetrycontract.TrajectoryCapturePolicyFull:
		// Allowed.
	default:
		writeError(w, http.StatusForbidden, telemetrycontract.TrajectoryErrCaptureDisabled,
			"Trajectory capture is disabled by policy", nil)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, trajectorySegmentRequestMaxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
			"Failed to read request body", nil)
		return
	}
	if len(body) > trajectorySegmentRequestMaxBody {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
			"Request body exceeds maximum size", nil)
		return
	}

	var req telemetrycontract.TrajectorySegmentPrepareRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
			"Invalid JSON request body", nil)
		return
	}

	if err := validateTrajectoryPrepareRequest(&req); err != nil {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment, err.Error(), nil)
		return
	}

	rawSize := req.ByteEnd - req.ByteStart
	maxSegRaw := s.maxTrajectorySegmentRawBytes()
	if rawSize > maxSegRaw {
		writeError(w, http.StatusRequestEntityTooLarge, telemetrycontract.TrajectoryErrSegmentTooLarge,
			fmt.Sprintf("raw segment size %d exceeds maximum %d bytes", rawSize, maxSegRaw), nil)
		return
	}
	// Compressed payload also cannot exceed the raw segment cap + generous gzip framing overhead.
	maxCompSize := maxSegRaw + 64*1024
	if req.CompressedSize > maxCompSize {
		writeError(w, http.StatusRequestEntityTooLarge, telemetrycontract.TrajectoryErrSegmentTooLarge,
			fmt.Sprintf("compressed segment size %d exceeds maximum %d bytes", req.CompressedSize, maxCompSize), nil)
		return
	}

	var attr *store.RunAttribution
	if caller.brokerID != "" {
		runID := strings.TrimSpace(req.RunID)
		if runID == "" {
			writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
				"run_id is required", map[string]interface{}{"reason": "run_mismatch"})
			return
		}
		attr, err = s.store.GetRunAttribution(ctx, runID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
					"run_id does not match a known run for this agent", map[string]interface{}{"reason": "run_mismatch"})
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		if attr == nil || attr.AgentID != agent.ID {
			writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
				"run_id does not match a known run for this agent", map[string]interface{}{"reason": "run_mismatch"})
			return
		}
	} else {
		attr, err = s.resolveTrajectoryRunAttribution(ctx, agent, caller.tokenRunID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
					"unable to resolve run attribution for agent", nil)
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
	}
	expectedHarness := s.expectedTrajectoryHarness(ctx, agent, attr)
	if err := validateTrajectoryPrepareHarness(req.Harness, expectedHarness); err != nil {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
			err.Error(), map[string]any{"reason": "harness_mismatch"})
		return
	}

	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Hub storage is not configured")
		return
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	hubID := s.usageLedgerHubID()
	originHubID := strings.TrimSpace(req.OriginHubID)
	if originHubID == "" {
		originHubID = hubID
	}

	// Best-effort, first-writer-wins recording of optional harness_version into
	// run_attribution.harness_build via a conditional UPDATE safe across
	// concurrent replicas. A transient store failure must not block the upload.
	if req.HarnessVersion != "" && (attr.HarnessBuild == nil || *attr.HarnessBuild == "") {
		if err := s.store.SetRunAttributionHarnessBuildIfUnset(ctx, attr.RunID, req.HarnessVersion); err != nil {
			slog.WarnContext(ctx, "trajectory segment prepare: failed to record harness_version on run_attribution",
				"agent_id", id, "run_id", attr.RunID, "error", err)
		}
	}

	// Check existing segment first so idempotent replays of already-committed
	// segments succeed even if the run later hit the cap, and so re-prepares
	// of pending segments don't double-count themselves against the run cap.
	existing, err := s.store.GetTrajectorySegmentByIdentity(ctx, store.TrajectorySegmentIdentity{
		AgentID:            attr.AgentID,
		RunID:              attr.RunID,
		Harness:            req.Harness,
		NativeRelativePath: req.NativeRelativePath,
		Generation:         req.Generation,
		ByteStart:          req.ByteStart,
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	}
	if existing != nil && existing.Status == telemetrycontract.TrajectorySegmentStatusCommitted {
		if existing.RawSHA256 == req.RawSHA256 &&
			existing.ByteEnd == req.ByteEnd &&
			equalOptionalInt64(existing.ArtifactSize, req.ArtifactSize) &&
			existing.ArtifactSHA256 == req.ArtifactSHA256 &&
			existing.SnapshotMethod == req.SnapshotMethod {
			if err := s.ensureTrajectorySegmentManifest(ctx, stor, existing, attr, agent); err != nil {
				writeTrajectoryManifestError(ctx, w, id, existing.ID, err)
				return
			}
			writeJSON(w, http.StatusOK, telemetrycontract.TrajectorySegmentPrepareResponse{
				SegmentID:  existing.ID,
				State:      telemetrycontract.TrajectorySegmentStateCommitted,
				ObjectPath: existing.ObjectPath,
			})
			return
		}
		writeError(w, http.StatusConflict, telemetrycontract.TrajectoryErrSegmentConflict,
			"segment identity is already committed with different content", nil)
		return
	}

	// For snapshot/export kinds, every segment of a generation must agree on
	// artifact_size, artifact_sha256, and snapshot_method so downstream
	// converters can unambiguously verify completeness from manifests alone.
	if req.ArtifactKind == telemetrycontract.TrajectoryArtifactKindSnapshot ||
		req.ArtifactKind == telemetrycontract.TrajectoryArtifactKindExport {
		genSeg, gerr := s.store.GetTrajectorySegmentForGeneration(
			ctx, attr.AgentID, attr.RunID, req.Harness, req.NativeRelativePath, req.Generation,
		)
		if gerr != nil && !errors.Is(gerr, store.ErrNotFound) {
			writeErrorFromErr(w, gerr, "")
			return
		}
		if genSeg != nil && (existing == nil || genSeg.ID != existing.ID) {
			if !equalOptionalInt64(genSeg.ArtifactSize, req.ArtifactSize) ||
				genSeg.ArtifactSHA256 != req.ArtifactSHA256 ||
				genSeg.SnapshotMethod != req.SnapshotMethod {
				writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
					"artifact_size, artifact_sha256, and snapshot_method must match existing segments of the same generation", nil)
				return
			}
		}
	}

	// If a pending row already exists and the re-prepare changes content
	// (hashes, compressed_size, byte_end, incomplete_tail, or snapshot metadata),
	// verify no object has been uploaded at the immutable ObjectPath yet. Once an
	// object exists at ObjectPath, it can never be overwritten or committed with
	// different content, and refreshing the pending row to smaller values would
	// shrink its apparent size while leaving the uploaded object behind.
	// Same-content re-prepares (e.g. lost-ACK replays) remain idempotent, and
	// probes that prepared without uploading can still refresh freely.
	if existing != nil && existing.Status == telemetrycontract.TrajectorySegmentStatusPending {
		contentChanged := existing.RawSHA256 != req.RawSHA256 ||
			existing.CompressedSHA256 != req.CompressedSHA256 ||
			existing.CompressedSize != req.CompressedSize ||
			existing.ByteEnd != req.ByteEnd ||
			existing.IncompleteTail != req.IncompleteTail ||
			!equalOptionalInt64(existing.ArtifactSize, req.ArtifactSize) ||
			existing.ArtifactSHA256 != req.ArtifactSHA256 ||
			existing.SnapshotMethod != req.SnapshotMethod
		if contentChanged {
			exists, existsErr := stor.Exists(ctx, existing.ObjectPath)
			if existsErr != nil {
				slog.ErrorContext(ctx, "trajectory segment prepare: failed to check existing object",
					"agent_id", id, "segment_id", existing.ID, "error", existsErr)
				RuntimeError(w, "Failed to verify existing trajectory segment object")
				return
			}
			if exists {
				writeError(w, http.StatusConflict, telemetrycontract.TrajectoryErrSegmentConflict,
					"segment object already exists; cannot change content of pending segment", nil)
				return
			}
		}
	}

	excludeID := ""
	chargedBytes := max(rawSize, req.CompressedSize)
	if existing != nil {
		excludeID = existing.ID
		// Maintain monotonic per-row high-water charge across pending refreshes.
		chargedBytes = max(chargedBytes, existing.ChargedBytes, existing.ByteEnd-existing.ByteStart, existing.CompressedSize)
	}
	// Enforce per-run byte and segment-row caps across all committed and pending
	// rows (including expired pending rows). Each row is charged its monotonic
	// high-water MAX(charged_bytes, byte_end - byte_start, compressed_size) so
	// orphaned uncommitted objects cannot bypass the storage bound by declaring
	// a tiny raw range with a larger compressed payload or by re-preparing to a
	// smaller size, and the per-run row cap prevents tiny segments from
	// inflating the database. No retention sweep exists in P5, so pending charges
	// persist for the lifetime of the run. Re-prepares of the same identity
	// (retries or repeated capture probes) reuse the existing row and exclude it
	// via excludeID; a successful capture probe followed by a client rebaseline
	// past that range leaves one uncommitted row per refusal->accept cycle.
	// Note: this check-then-insert accounting is not serialized per run in
	// wave 1, so concurrent prepares for the same run can overshoot
	// maxTrajectoryRunRawBytes by up to concurrency * maxSegmentRawBytes.
	usedRunBytes, err := s.store.SumTrajectoryRunRawBytes(ctx, attr.AgentID, attr.RunID, excludeID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if usedRunBytes+chargedBytes > s.maxTrajectoryRunRawBytes() {
		writeError(w, http.StatusRequestEntityTooLarge, telemetrycontract.TrajectoryErrRunCapExceeded,
			fmt.Sprintf("run trajectory cap of %d bytes exceeded", s.maxTrajectoryRunRawBytes()), nil)
		return
	}
	usedRunSegments, err := s.store.CountTrajectoryRunSegments(ctx, attr.AgentID, attr.RunID, excludeID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if usedRunSegments+1 > s.maxTrajectoryRunSegments() {
		writeError(w, http.StatusRequestEntityTooLarge, telemetrycontract.TrajectoryErrRunCapExceeded,
			fmt.Sprintf("run trajectory segment count cap of %d exceeded", s.maxTrajectoryRunSegments()), nil)
		return
	}

	objectPath := telemetrycontract.TrajectoryRawObjectPath(
		hubID, attr.ProjectID, attr.AgentID, attr.RunID,
		req.Harness, req.NativeRelativePath, req.Generation, req.ByteStart,
	)

	seg, err := s.store.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
		HubID:              hubID,
		OriginHubID:        originHubID,
		ProjectID:          attr.ProjectID,
		AgentID:            attr.AgentID,
		RunID:              attr.RunID,
		Harness:            req.Harness,
		NativeRelativePath: req.NativeRelativePath,
		ArtifactKind:       req.ArtifactKind,
		Generation:         req.Generation,
		ByteStart:          req.ByteStart,
		ByteEnd:            req.ByteEnd,
		RawSHA256:          req.RawSHA256,
		CompressedSize:     req.CompressedSize,
		ChargedBytes:       chargedBytes,
		CompressedSHA256:   req.CompressedSHA256,
		IncompleteTail:     req.IncompleteTail,
		SessionID:          req.SessionID,
		ArtifactSize:       copyOptionalInt64(req.ArtifactSize),
		ArtifactSHA256:     req.ArtifactSHA256,
		SnapshotMethod:     req.SnapshotMethod,
		UploadSource:       caller.uploadSource,
		ObjectPath:         objectPath,
		Status:             telemetrycontract.TrajectorySegmentStatusPending,
		NormalizeStatus:    telemetrycontract.TrajectoryNormalizeStatusPending,
		CreatedAt:          now,
		PrepareExpiresAt:   now.Add(s.trajectoryPrepareTTLDuration()),
	})
	if err != nil {
		if errors.Is(err, store.ErrTrajectorySegmentConflict) {
			writeError(w, http.StatusConflict, telemetrycontract.TrajectoryErrSegmentConflict,
				"segment identity is already committed with different content", nil)
			return
		}
		if errors.Is(err, store.ErrTrajectoryGenerationMismatch) {
			writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
				"artifact_size, artifact_sha256, and snapshot_method must match existing segments of the same generation", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if seg.Status == telemetrycontract.TrajectorySegmentStatusCommitted {
		if err := s.ensureTrajectorySegmentManifest(ctx, stor, seg, attr, agent); err != nil {
			writeTrajectoryManifestError(ctx, w, id, seg.ID, err)
			return
		}
		writeJSON(w, http.StatusOK, telemetrycontract.TrajectorySegmentPrepareResponse{
			SegmentID:  seg.ID,
			State:      telemetrycontract.TrajectorySegmentStateCommitted,
			ObjectPath: seg.ObjectPath,
		})
		return
	}

	uploadInst, err := s.buildTrajectoryUploadInstruction(ctx, r, stor, seg, caller.brokerID, now)
	if err != nil {
		slog.ErrorContext(ctx, "trajectory segment prepare: failed to issue upload URL",
			"agent_id", seg.AgentID, "segment_id", seg.ID, "provider", stor.Provider(), "error", err)
		RuntimeError(w, "Failed to issue trajectory segment upload URL")
		return
	}

	writeJSON(w, http.StatusOK, telemetrycontract.TrajectorySegmentPrepareResponse{
		SegmentID:  seg.ID,
		State:      telemetrycontract.TrajectorySegmentStateUploadRequired,
		ObjectPath: seg.ObjectPath,
		Upload:     uploadInst,
	})
}

// normalizeTrajectoryHarness canonicalizes a harness identifier for trajectory
// harness binding comparisons, falling back to lowercased trimmed text for
// custom/non-builtin harness names.
func normalizeTrajectoryHarness(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if c := canonicalHarnessName(trimmed); c != "" {
		return c
	}
	return strings.ToLower(trimmed)
}

// expectedTrajectoryHarness returns the canonical harness expected for a
// trajectory segment prepare request: run_attribution.harness first, then
// falling back to the agent's own harness/config when run_attribution.harness
// is empty (for example, pre-existing runs created before CanonicalHarnessName
// covered all registered harnesses). Returns "" when the agent's harness is
// unknown so prepare fails closed only where the truth is known.
func (s *Server) expectedTrajectoryHarness(ctx context.Context, agent *store.Agent, attr *store.RunAttribution) string {
	if attr != nil {
		if h := normalizeTrajectoryHarness(attr.Harness); h != "" {
			return h
		}
	}
	if agent == nil || !agentNamesHarness(agent) {
		return ""
	}
	if h := normalizeTrajectoryHarness(storedAgentHarness(agent)); h != "" {
		return h
	}
	if h := normalizeTrajectoryHarness(s.resolveAgentHarnessType(ctx, agent)); h != "" && h != "generic" {
		return h
	}
	return ""
}

// validateTrajectoryPrepareHarness binds reqHarness to expectedHarness. If
// expectedHarness is known (non-empty) and differs from reqHarness after
// canonicalization, prepare rejects the request with 400 invalid_segment
// (reason: harness_mismatch). When expectedHarness is empty/unknown or
// reqHarness is omitted, this check passes (on the HTTP route,
// validateTrajectoryPrepareRequest separately requires a supported harness).
func validateTrajectoryPrepareHarness(reqHarness, expectedHarness string) error {
	want := normalizeTrajectoryHarness(expectedHarness)
	got := normalizeTrajectoryHarness(reqHarness)
	if want == "" || got == "" || want == got {
		return nil
	}
	return fmt.Errorf("harness_mismatch: request harness %q does not match agent harness %q", reqHarness, want)
}

func validateTrajectoryPrepareRequest(req *telemetrycontract.TrajectorySegmentPrepareRequest) error {
	rule, err := telemetrycontract.MatchTrajectoryArtifactRule(req.Harness, req.NativeRelativePath)
	if err != nil {
		return err
	}
	if req.ArtifactKind != rule.Kind {
		return fmt.Errorf("artifact_kind %q does not match rule kind %q", req.ArtifactKind, rule.Kind)
	}
	if req.ContentEncoding != telemetrycontract.TrajectoryContentEncodingGzip {
		return fmt.Errorf("unsupported content_encoding %q", req.ContentEncoding)
	}
	if req.Generation < 0 {
		return fmt.Errorf("generation must be non-negative")
	}
	if req.ByteStart < 0 || req.ByteEnd <= req.ByteStart {
		return fmt.Errorf("invalid byte range [%d, %d)", req.ByteStart, req.ByteEnd)
	}
	switch req.ArtifactKind {
	case telemetrycontract.TrajectoryArtifactKindJSONLAppend:
		if req.ArtifactSize != nil {
			return fmt.Errorf("artifact_size is not allowed for artifact_kind %q", req.ArtifactKind)
		}
		if req.ArtifactSHA256 != "" {
			return fmt.Errorf("artifact_sha256 is not allowed for artifact_kind %q", req.ArtifactKind)
		}
		if req.SnapshotMethod != "" {
			return fmt.Errorf("snapshot_method is not allowed for artifact_kind %q", req.ArtifactKind)
		}
	case telemetrycontract.TrajectoryArtifactKindSnapshot, telemetrycontract.TrajectoryArtifactKindExport:
		if req.ArtifactSize == nil || *req.ArtifactSize <= 0 {
			return fmt.Errorf("artifact_size must be positive for artifact_kind %q", req.ArtifactKind)
		}
		if req.ByteEnd > *req.ArtifactSize {
			return fmt.Errorf("byte_end %d exceeds artifact_size %d", req.ByteEnd, *req.ArtifactSize)
		}
		if !isValidHexSHA256(req.ArtifactSHA256) {
			return fmt.Errorf("artifact_sha256 must be a 64-character lowercase hex digest")
		}
		if req.IncompleteTail {
			return fmt.Errorf("incomplete_tail must be false for artifact_kind %q", req.ArtifactKind)
		}
		if req.ArtifactKind == telemetrycontract.TrajectoryArtifactKindSnapshot {
			if req.SnapshotMethod != "" &&
				req.SnapshotMethod != telemetrycontract.TrajectorySnapshotMethodVacuumInto &&
				req.SnapshotMethod != telemetrycontract.TrajectorySnapshotMethodRawCopy &&
				req.SnapshotMethod != telemetrycontract.TrajectorySnapshotMethodRawCopyTar {
				return fmt.Errorf("unsupported snapshot_method %q", req.SnapshotMethod)
			}
		} else if req.SnapshotMethod != "" {
			return fmt.Errorf("snapshot_method is not allowed for artifact_kind %q", req.ArtifactKind)
		}
	default:
		return fmt.Errorf("unsupported artifact_kind %q", req.ArtifactKind)
	}
	if req.CompressedSize <= 0 {
		return fmt.Errorf("compressed_size must be positive")
	}
	rawSize := req.ByteEnd - req.ByteStart
	if maxCompForRaw := maxTrajectoryCompressedSizeForRaw(rawSize); req.CompressedSize > maxCompForRaw {
		return fmt.Errorf("compressed_size %d exceeds deflate worst-case bound %d for raw size %d",
			req.CompressedSize, maxCompForRaw, rawSize)
	}
	if !isValidHexSHA256(req.RawSHA256) {
		return fmt.Errorf("raw_sha256 must be a 64-character lowercase hex digest")
	}
	if !isValidHexSHA256(req.CompressedSHA256) {
		return fmt.Errorf("compressed_sha256 must be a 64-character lowercase hex digest")
	}
	if len(req.SessionID) > trajectoryMetadataFieldMaxLen {
		return fmt.Errorf("session_id exceeds maximum length of %d bytes", trajectoryMetadataFieldMaxLen)
	}
	if !isPrintableTrajectoryField(req.SessionID) {
		return fmt.Errorf("session_id must contain only printable UTF-8 characters")
	}
	if req.OriginHubID != "" {
		if err := validateTrajectoryOriginHubID(req.OriginHubID); err != nil {
			return err
		}
	}
	if err := telemetrycontract.ValidateTrajectoryHarnessVersion(req.HarnessVersion); err != nil {
		return err
	}
	return nil
}

// validateTrajectoryOriginHubID validates a client-supplied origin_hub_id
// using the shared telemetrycontract hub-ID syntax validator (1..128 bytes of
// [A-Za-z0-9._:-], excluding "." and "..", with no surrounding whitespace).
func validateTrajectoryOriginHubID(raw string) error {
	if raw == "" {
		return nil
	}
	if err := telemetrycontract.ValidateHubID(raw); err != nil {
		return fmt.Errorf("invalid origin_hub_id: %w", err)
	}
	return nil
}

func isPrintableTrajectoryField(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// buildTrajectoryUploadInstruction produces either a GCS V4 no-overwrite signed
// PUT URL or a Hub-proxied HMAC capability PUT URL (for ProviderLocal or GCS
// deployments without signBlob permission).
func (s *Server) buildTrajectoryUploadInstruction(
	ctx context.Context,
	r *http.Request,
	stor storage.Storage,
	seg *store.TrajectorySegment,
	brokerID string,
	now time.Time,
) (*telemetrycontract.TrajectorySegmentUploadInstruction, error) {
	ttl := s.trajectoryUploadURLTTLDuration()
	expiresAt := now.Add(ttl)

	if stor.Provider() == storage.ProviderGCS {
		zero := int64(0)
		signed, err := stor.GenerateSignedURL(ctx, seg.ObjectPath, storage.SignedURLOptions{
			Method:             http.MethodPut,
			Expires:            ttl,
			ContentType:        trajectoryContentTypeGzip,
			ContentLengthRange: &storage.ContentLengthRange{Min: seg.CompressedSize, Max: seg.CompressedSize},
			IfGenerationMatch:  &zero,
		})
		if err == nil && signed != nil && signed.URL != "" {
			headers := make(map[string]string, len(signed.Headers)+1)
			for k, v := range signed.Headers {
				headers[k] = v
			}
			if _, ok := headers["Content-Type"]; !ok {
				headers["Content-Type"] = trajectoryContentTypeGzip
			}
			exp := signed.Expires
			if exp.IsZero() {
				exp = expiresAt
			}
			return &telemetrycontract.TrajectorySegmentUploadInstruction{
				Method:    http.MethodPut,
				URL:       signed.URL,
				Headers:   headers,
				ExpiresAt: exp.UTC().Format(time.RFC3339),
			}, nil
		}
		// Fallback for GCS without signBlob (e.g. Workload Identity without
		// iam.serviceAccounts.signBlob): route through the Hub-proxied PUT
		// endpoint, which enforces IfGenerationMatch=0 on GCS directly.
		slog.WarnContext(ctx, "trajectory segment prepare: GCS signed URL unavailable; falling back to Hub-proxied PUT",
			"agent_id", seg.AgentID, "segment_id", seg.ID, "error", err)
	}

	sigQuery, err := s.signTrajectoryUploadURL(seg.AgentID, seg.ID, seg.CompressedSize, seg.CompressedSHA256, expiresAt)
	if err != nil {
		return nil, err
	}
	contentPath := telemetrycontract.TrajectorySegmentContentAgentPath(seg.AgentID, seg.ID)
	if brokerID != "" {
		contentPath = telemetrycontract.TrajectorySegmentContentBrokerPath(brokerID, seg.AgentID, seg.ID)
	}
	uploadURL := s.trajectoryProxyBaseURL(r) + contentPath + "?" + sigQuery
	return &telemetrycontract.TrajectorySegmentUploadInstruction{
		Method: http.MethodPut,
		URL:    uploadURL,
		Headers: map[string]string{
			"Content-Type": trajectoryContentTypeGzip,
		},
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
	}, nil
}

// trajectoryProxyBaseURL returns the base URL for Hub-proxied trajectory
// segment PUTs so the upload URL's scheme and host match the Hub URL the agent
// actually called. Starting from s.requestBaseURL(r) (which honours
// X-Forwarded-Host and X-Forwarded-Proto only when the immediate peer is in
// server.trusted_proxies), it checks the Hub's configured candidate endpoints
// (AgentEndpoint, HubEndpointForAgents, Public, Operator, InternalURL): if the
// effective request host matches a candidate's host:port (normalising default
// ports :443/:80), it returns that candidate's scheme with the exact request
// host string (fixing TLS-terminating proxies without server.trusted_proxies
// while matching the client's exact-Host origin check). Otherwise it returns
// s.requestBaseURL(r), preserving broker-rewritten internal and
// container-bridge endpoints.
func (s *Server) trajectoryProxyBaseURL(r *http.Request) string {
	base := s.requestBaseURL(r)
	baseU, err := url.Parse(base)
	reqHost := ""
	if err == nil {
		reqHost = strings.TrimSpace(baseU.Host)
	}
	if reqHost != "" {
		endpoints := s.HubEndpoints()
		candidates := []string{
			s.config.AgentEndpoint,
			s.HubEndpointFor(HubEndpointForAgents),
			endpoints.Public,
			endpoints.Operator,
			s.config.InternalURL,
		}
		for _, raw := range candidates {
			ep := strings.TrimRight(strings.TrimSpace(raw), "/")
			if ep == "" {
				continue
			}
			u, parseErr := url.Parse(ep)
			if parseErr != nil || u.Scheme == "" || u.Host == "" {
				continue
			}
			if trajectoryHostPortMatches(reqHost, u.Host, u.Scheme) {
				return u.Scheme + "://" + reqHost + strings.TrimRight(u.Path, "/")
			}
		}
	}
	return base
}

func trajectoryHostPortMatches(reqHost, candHost, candScheme string) bool {
	if strings.EqualFold(reqHost, candHost) {
		return true
	}
	cHost, cPort := trajectorySplitHostPort(candHost, candScheme)
	reqH, reqP := trajectorySplitHostPort(reqHost, candScheme)
	return cHost != "" && strings.EqualFold(reqH, cHost) && reqP == cPort
}

func trajectorySplitHostPort(hostport, defaultScheme string) (host, port string) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return h, p
	}
	host = strings.Trim(hostport, "[]")
	switch strings.ToLower(defaultScheme) {
	case "https":
		return host, "443"
	case "http":
		return host, "80"
	default:
		return host, ""
	}
}

// handleAgentTrajectorySegmentContent serves
// PUT /api/v1/agents/{id}/trajectory/segments/{segment_id}/content.
// Used for ProviderLocal and as the Hub-proxied fallback when GCS signBlob is
// unavailable. Requires BOTH agent-self JWT auth AND a valid HMAC capability
// query signature. Enforces no-overwrite semantics:
//   - object does not exist -> atomically creates it, returns 200
//   - object already exists with identical bytes -> returns 200
//   - object already exists with different bytes -> returns 412 Precondition Failed
func (s *Server) handleAgentTrajectorySegmentContent(w http.ResponseWriter, r *http.Request, id, segmentID string) {
	if r.Method == http.MethodGet {
		s.handleAgentTrajectorySegmentContentRead(w, r, id, segmentID)
		return
	}
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodPut {
		MethodNotAllowed(w, http.MethodGet, http.MethodPut)
		return
	}

	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent == nil {
		Unauthorized(w)
		return
	}
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Agents can only upload their own trajectory segments", nil)
		return
	}

	s.putTrajectorySegmentContentCore(w, r, id, segmentID)
}

// handleBrokerTrajectorySegmentContent serves
// PUT /api/v1/brokers/{bid}/agents/{id}/trajectory/segments/{segment_id}/content.
func (s *Server) handleBrokerTrajectorySegmentContent(w http.ResponseWriter, r *http.Request, brokerID, agentID, segmentID string) {
	if _, ok := s.authenticateBrokerTrajectoryAgent(w, r, http.MethodPut, brokerID, agentID); !ok {
		return
	}
	s.putTrajectorySegmentContentCore(w, r, agentID, segmentID)
}

func (s *Server) putTrajectorySegmentContentCore(w http.ResponseWriter, r *http.Request, id, segmentID string) {
	ctx := r.Context()

	seg, err := s.store.GetTrajectorySegment(ctx, segmentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Trajectory segment")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if seg.AgentID != id {
		NotFound(w, "Trajectory segment")
		return
	}

	now := time.Now().UTC()
	if !s.verifyTrajectoryUploadSignature(r, id, seg.ID, seg.CompressedSize, seg.CompressedSHA256, now) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Invalid or expired trajectory upload signature", nil)
		return
	}

	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Hub storage is not configured")
		return
	}

	// Stream the upload body directly into storage while hashing and enforcing
	// the exact compressed_size and compressed_sha256 bound to the HMAC.
	// On size or hash mismatch, trajectoryVerifyingReader returns an error
	// before EOF so neither LocalStorage (temp file unlinked) nor GCSStorage
	// (CloseWithError + cancel) finalizes corrupt bytes at the immutable path.
	vr := newTrajectoryVerifyingReader(r.Body, seg.CompressedSize, seg.CompressedSHA256)
	zero := int64(0)
	_, err = stor.Upload(ctx, seg.ObjectPath, vr, storage.UploadOptions{
		ContentType:       trajectoryContentTypeGzip,
		IfGenerationMatch: &zero,
	})
	if err == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if errors.Is(err, errTrajectoryUploadSizeMismatch) {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
			fmt.Sprintf("uploaded size %d does not match expected compressed_size %d", vr.bytesRead, seg.CompressedSize), nil)
		return
	}
	if errors.Is(err, errTrajectoryUploadHashMismatch) {
		writeError(w, http.StatusUnprocessableEntity, telemetrycontract.TrajectoryErrVerificationFailed,
			"uploaded compressed_sha256 does not match prepared segment", nil)
		return
	}
	if vr.readErr != nil {
		BadRequest(w, "Failed to read upload body")
		return
	}
	if !errors.Is(err, storage.ErrPreconditionFailed) {
		slog.ErrorContext(ctx, "trajectory segment upload failed",
			"agent_id", id, "segment_id", seg.ID, "error", err)
		RuntimeError(w, "Failed to store trajectory segment")
		return
	}

	// If the storage backend returned 412 before the stream reached EOF (e.g.
	// GCS mid-stream chunk rejection), finish verifying the client body so we
	// never return 200 for a corrupt or wrong-sized upload.
	if !vr.verified {
		if _, drainErr := io.Copy(io.Discard, vr); drainErr != nil {
			if errors.Is(drainErr, errTrajectoryUploadSizeMismatch) {
				writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
					fmt.Sprintf("uploaded size %d does not match expected compressed_size %d", vr.bytesRead, seg.CompressedSize), nil)
				return
			}
			if errors.Is(drainErr, errTrajectoryUploadHashMismatch) {
				writeError(w, http.StatusUnprocessableEntity, telemetrycontract.TrajectoryErrVerificationFailed,
					"uploaded compressed_sha256 does not match prepared segment", nil)
				return
			}
			BadRequest(w, "Failed to read upload body")
			return
		}
	}

	// Object already exists: identical bytes -> 200, different bytes -> 412.
	identical, cmpErr := storageObjectMatchesHash(ctx, stor, seg.ObjectPath, seg.CompressedSize, seg.CompressedSHA256)
	if cmpErr != nil {
		slog.ErrorContext(ctx, "trajectory segment upload: failed to compare existing object",
			"agent_id", id, "segment_id", seg.ID, "error", cmpErr)
		RuntimeError(w, "Failed to verify existing trajectory segment")
		return
	}
	if identical {
		w.WriteHeader(http.StatusOK)
		return
	}
	writeError(w, http.StatusPreconditionFailed, telemetrycontract.TrajectoryErrSegmentConflict,
		"trajectory segment object already exists with different bytes", nil)
}

type trajectoryVerifyingReader struct {
	r            io.Reader
	hash         hash.Hash
	expectedSize int64
	expectedHash string
	bytesRead    int64
	verified     bool
	readErr      error
}

func newTrajectoryVerifyingReader(body io.Reader, expectedSize int64, expectedSHA256 string) *trajectoryVerifyingReader {
	return &trajectoryVerifyingReader{
		r:            io.LimitReader(body, expectedSize+1),
		hash:         sha256.New(),
		expectedSize: expectedSize,
		expectedHash: expectedSHA256,
	}
}

func (v *trajectoryVerifyingReader) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	if n > 0 {
		v.bytesRead += int64(n)
		if v.bytesRead > v.expectedSize {
			return 0, errTrajectoryUploadSizeMismatch
		}
		_, _ = v.hash.Write(p[:n])
	}
	if err == io.EOF {
		if v.bytesRead != v.expectedSize {
			return 0, errTrajectoryUploadSizeMismatch
		}
		if hex.EncodeToString(v.hash.Sum(nil)) != v.expectedHash {
			return 0, errTrajectoryUploadHashMismatch
		}
		v.verified = true
		return n, io.EOF
	}
	if err != nil {
		v.readErr = err
		return n, err
	}
	return n, nil
}

type trajectoryCountingReader struct {
	r io.Reader
	n *int64
}

func (c *trajectoryCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += int64(n)
	return n, err
}

func storageObjectMatchesHash(ctx context.Context, stor storage.Storage, objectPath string, expectedSize int64, expectedSHA256 string) (bool, error) {
	rc, _, err := stor.Download(ctx, objectPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = rc.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(rc, expectedSize+1))
	if err != nil {
		return false, err
	}
	if n != expectedSize {
		return false, nil
	}
	return hex.EncodeToString(h.Sum(nil)) == expectedSHA256, nil
}

// handleAgentTrajectorySegmentsCommit serves
// POST /api/v1/agents/{id}/trajectory/segments:commit.
func (s *Server) handleAgentTrajectorySegmentsCommit(w http.ResponseWriter, r *http.Request, id string) {
	if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent == nil {
		Unauthorized(w)
		return
	}
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Agents can only commit their own trajectory segments", nil)
		return
	}

	s.commitTrajectorySegmentCore(w, r, id)
}

// handleBrokerTrajectorySegmentsCommit serves
// POST /api/v1/brokers/{bid}/agents/{id}/trajectory/segments:commit.
func (s *Server) handleBrokerTrajectorySegmentsCommit(w http.ResponseWriter, r *http.Request, brokerID, agentID string) {
	if _, ok := s.authenticateBrokerTrajectoryAgent(w, r, http.MethodPost, brokerID, agentID); !ok {
		return
	}
	s.commitTrajectorySegmentCore(w, r, agentID)
}

func (s *Server) commitTrajectorySegmentCore(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	body, err := io.ReadAll(io.LimitReader(r.Body, trajectorySegmentRequestMaxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
			"Failed to read request body", nil)
		return
	}
	if len(body) > trajectorySegmentRequestMaxBody {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
			"Request body exceeds maximum size", nil)
		return
	}

	var req telemetrycontract.TrajectorySegmentCommitRequest
	if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.SegmentID) == "" {
		writeError(w, http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment,
			"segment_id is required", nil)
		return
	}

	seg, err := s.store.GetTrajectorySegment(ctx, req.SegmentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Trajectory segment")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if seg.AgentID != id {
		NotFound(w, "Trajectory segment")
		return
	}

	stor := s.GetStorage()
	if stor == nil {
		RuntimeError(w, "Hub storage is not configured")
		return
	}

	// Idempotent replay of an already-committed segment. Backfill the immutable
	// manifest if a prior commit persisted the DB transition but failed before
	// writing the manifest object to storage.
	if seg.Status == telemetrycontract.TrajectorySegmentStatusCommitted {
		if err := s.ensureTrajectorySegmentManifest(ctx, stor, seg, nil, nil); err != nil {
			writeTrajectoryManifestError(ctx, w, id, seg.ID, err)
			return
		}
		writeJSON(w, http.StatusOK, telemetrycontract.TrajectorySegmentCommitResponse{
			State:        telemetrycontract.TrajectorySegmentStateCommitted,
			SegmentID:    seg.ID,
			ManifestPath: seg.ManifestPath,
		})
		return
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	if now.After(seg.PrepareExpiresAt) {
		writeError(w, http.StatusGone, telemetrycontract.TrajectoryErrSegmentExpired,
			"prepared segment has expired; prepare again", nil)
		return
	}

	if err := s.verifyStoredTrajectorySegment(ctx, stor, seg); err != nil {
		if errors.Is(err, errTrajectoryObjectConflict) {
			writeError(w, http.StatusConflict, telemetrycontract.TrajectoryErrObjectConflict,
				err.Error(), nil)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, telemetrycontract.TrajectoryErrVerificationFailed,
			err.Error(), nil)
		return
	}

	if s.trajectoryCommitAfterVerifyHook != nil {
		s.trajectoryCommitAfterVerifyHook(ctx, seg)
	}

	// Resolve run_attribution to stamp the immutable Hub-authored manifest.
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	attr, err := s.resolveTrajectoryRunAttribution(ctx, agent, seg.RunID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	manifestPath := telemetrycontract.TrajectoryRawManifestPath(seg.ObjectPath)
	commitTimestamp := now

	// Check whether a manifest already exists before committing the DB row so
	// a pre-existing mismatched manifest fails with 409 without mutating DB
	// state, and a pre-existing matching manifest preserves its committed_at.
	manifestExists, err := stor.Exists(ctx, manifestPath)
	if err != nil {
		slog.ErrorContext(ctx, "trajectory segment commit: failed to check existing manifest",
			"agent_id", id, "segment_id", seg.ID, "error", err)
		RuntimeError(w, "Failed to check trajectory segment manifest")
		return
	}
	if manifestExists {
		existingCommittedAt, verr := verifyExistingTrajectoryManifest(ctx, stor, manifestPath, seg, attr)
		if verr != nil {
			if errors.Is(verr, errTrajectoryObjectConflict) {
				writeError(w, http.StatusConflict, telemetrycontract.TrajectoryErrObjectConflict,
					"existing trajectory manifest mismatch: "+verr.Error(), nil)
				return
			}
			writeError(w, http.StatusUnprocessableEntity, telemetrycontract.TrajectoryErrVerificationFailed,
				"existing trajectory manifest mismatch: "+verr.Error(), nil)
			return
		}
		if !existingCommittedAt.IsZero() {
			commitTimestamp = existingCommittedAt
		}
	}

	// Fence and commit the DB row BEFORE uploading the immutable manifest so a
	// concurrent prepare refresh (422) or conflicting commit (409) can never
	// publish an orphaned manifest to object storage while leaving the DB row
	// pending. If the subsequent manifest upload fails transiently, retrying
	// commit or prepare backfills the manifest from the committed DB row.
	committed, err := s.store.CommitTrajectorySegment(ctx, seg.ID, manifestPath, commitTimestamp, store.TrajectorySegmentCommitExpectation{
		ByteEnd:          seg.ByteEnd,
		RawSHA256:        seg.RawSHA256,
		CompressedSize:   seg.CompressedSize,
		CompressedSHA256: seg.CompressedSHA256,
		IncompleteTail:   seg.IncompleteTail,
		SessionID:        seg.SessionID,
		ArtifactSize:     copyOptionalInt64(seg.ArtifactSize),
		ArtifactSHA256:   seg.ArtifactSHA256,
		SnapshotMethod:   seg.SnapshotMethod,
	})
	if err != nil {
		if errors.Is(err, store.ErrTrajectorySegmentConflict) {
			writeError(w, http.StatusConflict, telemetrycontract.TrajectoryErrSegmentConflict,
				"segment identity is already committed with different content", nil)
			return
		}
		if errors.Is(err, store.ErrTrajectorySegmentModified) {
			writeError(w, http.StatusUnprocessableEntity, telemetrycontract.TrajectoryErrVerificationFailed,
				"prepared segment was modified concurrently before commit; re-verify and retry", nil)
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if !manifestExists {
		manifestCommittedAt := commitTimestamp
		if committed.CommittedAt != nil && !committed.CommittedAt.IsZero() {
			manifestCommittedAt = committed.CommittedAt.UTC().Truncate(time.Microsecond)
		}
		if err := uploadTrajectorySegmentManifest(ctx, stor, manifestPath, committed, attr, agent, manifestCommittedAt); err != nil {
			writeTrajectoryManifestError(ctx, w, id, committed.ID, err)
			return
		}
	}

	writeJSON(w, http.StatusOK, telemetrycontract.TrajectorySegmentCommitResponse{
		State:        telemetrycontract.TrajectorySegmentStateCommitted,
		SegmentID:    committed.ID,
		ManifestPath: committed.ManifestPath,
	})
}

func writeTrajectoryManifestError(ctx context.Context, w http.ResponseWriter, agentID, segmentID string, err error) {
	if errors.Is(err, errTrajectoryObjectConflict) {
		writeError(w, http.StatusConflict, telemetrycontract.TrajectoryErrObjectConflict, err.Error(), nil)
		return
	}
	slog.ErrorContext(ctx, "trajectory segment commit: failed to write manifest",
		"agent_id", agentID, "segment_id", segmentID, "error", err)
	RuntimeError(w, "Failed to write trajectory segment manifest")
}

// ensureTrajectorySegmentManifest verifies that an already-committed segment's
// immutable manifest exists in object storage, backfilling it from the DB row
// if a prior commit persisted the DB transition before failing the upload.
func (s *Server) ensureTrajectorySegmentManifest(
	ctx context.Context,
	stor storage.Storage,
	seg *store.TrajectorySegment,
	attr *store.RunAttribution,
	agent *store.Agent,
) error {
	manifestPath := seg.ManifestPath
	if manifestPath == "" {
		manifestPath = telemetrycontract.TrajectoryRawManifestPath(seg.ObjectPath)
	}
	exists, err := stor.Exists(ctx, manifestPath)
	if err != nil {
		return fmt.Errorf("check trajectory segment manifest: %w", err)
	}
	if exists {
		return nil
	}
	if agent == nil {
		agent, err = s.store.GetAgent(ctx, seg.AgentID)
		if err != nil {
			return err
		}
	}
	if attr == nil {
		attr, err = s.resolveTrajectoryRunAttribution(ctx, agent, seg.RunID)
		if err != nil {
			return err
		}
	}
	committedAt := time.Now().UTC().Truncate(time.Microsecond)
	if seg.CommittedAt != nil && !seg.CommittedAt.IsZero() {
		committedAt = seg.CommittedAt.UTC().Truncate(time.Microsecond)
	}
	return uploadTrajectorySegmentManifest(ctx, stor, manifestPath, seg, attr, agent, committedAt)
}

func uploadTrajectorySegmentManifest(
	ctx context.Context,
	stor storage.Storage,
	manifestPath string,
	seg *store.TrajectorySegment,
	attr *store.RunAttribution,
	agent *store.Agent,
	committedAt time.Time,
) error {
	manifestBytes, err := buildTrajectorySegmentManifestJSON(seg, attr, agent, committedAt)
	if err != nil {
		return fmt.Errorf("build trajectory segment manifest: %w", err)
	}
	zero := int64(0)
	_, err = stor.Upload(ctx, manifestPath, bytes.NewReader(manifestBytes), storage.UploadOptions{
		ContentType:       "application/json",
		IfGenerationMatch: &zero,
	})
	if errors.Is(err, storage.ErrPreconditionFailed) {
		_, verr := verifyExistingTrajectoryManifest(ctx, stor, manifestPath, seg, attr)
		if verr != nil {
			return fmt.Errorf("existing trajectory manifest mismatch: %w", verr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("write trajectory segment manifest: %w", err)
	}
	return nil
}

func (s *Server) verifyStoredTrajectorySegment(ctx context.Context, stor storage.Storage, seg *store.TrajectorySegment) error {
	obj, err := stor.GetObject(ctx, seg.ObjectPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("%w", errTrajectoryObjectNotFound)
		}
		return fmt.Errorf("failed to stat segment object: %w", err)
	}
	if obj.Size != seg.CompressedSize {
		return fmt.Errorf("%w: segment object size %d does not match expected %d", errTrajectoryObjectConflict, obj.Size, seg.CompressedSize)
	}

	rc, _, err := stor.Download(ctx, seg.ObjectPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("%w", errTrajectoryObjectNotFound)
		}
		return fmt.Errorf("failed to download segment object: %w", err)
	}
	defer func() { _ = rc.Close() }()

	compHash := sha256.New()
	var compLen int64
	compReader := &trajectoryCountingReader{
		r: io.TeeReader(io.LimitReader(rc, seg.CompressedSize+1), compHash),
		n: &compLen,
	}

	gz, err := gzip.NewReader(compReader)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip content: %w", errTrajectoryObjectConflict, err)
	}
	defer func() { _ = gz.Close() }()

	expectedRawLen := seg.ByteEnd - seg.ByteStart
	rawHash := sha256.New()
	rawLen, err := io.Copy(rawHash, io.LimitReader(gz, expectedRawLen+1))
	if err != nil {
		return fmt.Errorf("%w: failed to decompress gzip content: %w", errTrajectoryObjectConflict, err)
	}
	if rawLen != expectedRawLen {
		return fmt.Errorf("%w: decompressed raw length %d does not match expected %d", errTrajectoryObjectConflict, rawLen, expectedRawLen)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("%w: corrupt gzip trailer: %w", errTrajectoryObjectConflict, err)
	}
	// Drain any remaining compressed bytes (up to the +1 limit) so compLen and
	// compHash cover the entire stored object without buffering it in memory.
	if _, err := io.Copy(io.Discard, compReader); err != nil {
		return fmt.Errorf("failed to read segment object: %w", err)
	}
	if compLen != seg.CompressedSize {
		return fmt.Errorf("%w: segment object byte length %d does not match expected %d", errTrajectoryObjectConflict, compLen, seg.CompressedSize)
	}
	if hex.EncodeToString(compHash.Sum(nil)) != seg.CompressedSHA256 {
		return fmt.Errorf("%w: compressed_sha256 mismatch", errTrajectoryObjectConflict)
	}
	if hex.EncodeToString(rawHash.Sum(nil)) != seg.RawSHA256 {
		return fmt.Errorf("%w: raw_sha256 mismatch", errTrajectoryObjectConflict)
	}
	return nil
}

// buildTrajectorySegmentManifestJSON serializes the Hub-authored manifest for
// seg and stamps manifest_digest as the lowercase hex SHA-256 of the JSON
// encoding with "manifest_digest":"" present (verifiers must blank the field,
// not omit it). Both the object path and the manifest use seg.Harness as the
// single canonical harness source.
func buildTrajectorySegmentManifestJSON(seg *store.TrajectorySegment, attr *store.RunAttribution, agent *store.Agent, committedAt time.Time) ([]byte, error) {
	uploadSource := seg.UploadSource
	if uploadSource == "" {
		uploadSource = telemetrycontract.TrajectoryUploadSourceAgent
	}
	agentSlug := attr.AgentSlug
	if agentSlug == "" && agent != nil {
		agentSlug = agent.Slug
	}
	var parentAgentID string
	if agent != nil && len(agent.Ancestry) > 1 {
		parentAgentID = agent.Ancestry[len(agent.Ancestry)-1]
	}
	var harnessConfigDigest string
	if attr.HarnessConfigDigest != nil {
		harnessConfigDigest = *attr.HarnessConfigDigest
	}
	var templateDigest string
	if attr.TemplateDigest != nil {
		templateDigest = *attr.TemplateDigest
	}
	var harnessVersion string
	if attr.HarnessBuild != nil {
		harnessVersion = *attr.HarnessBuild
	}
	var labelsAtLaunch map[string]string
	if len(attr.LabelsAtLaunch) > 0 {
		labelsAtLaunch = make(map[string]string, len(attr.LabelsAtLaunch))
		for k, v := range attr.LabelsAtLaunch {
			labelsAtLaunch[k] = v
		}
	}
	m := telemetrycontract.TrajectorySegmentManifest{
		SchemaVersion:       telemetrycontract.TrajectoryManifestSchemaVersion,
		HubID:               seg.HubID,
		OriginHubID:         seg.OriginHubID,
		ProjectID:           attr.ProjectID,
		AgentID:             attr.AgentID,
		AgentSlug:           agentSlug,
		ParentAgentID:       parentAgentID,
		RunID:               attr.RunID,
		LaunchID:            attr.LaunchID,
		Harness:             seg.Harness,
		HarnessConfig:       attr.HarnessConfig,
		HarnessConfigDigest: harnessConfigDigest,
		HarnessVersion:      harnessVersion,
		Template:            attr.Template,
		TemplateDigest:      templateDigest,
		LabelsAtLaunch:      labelsAtLaunch,
		BillingUserID:       copyUsageStringPtr(attr.BillingUserID),
		NativeRelativePath:  seg.NativeRelativePath,
		ArtifactKind:        seg.ArtifactKind,
		Generation:          seg.Generation,
		ByteStart:           seg.ByteStart,
		ByteEnd:             seg.ByteEnd,
		RawSHA256:           seg.RawSHA256,
		CompressedSize:      seg.CompressedSize,
		CompressedSHA256:    seg.CompressedSHA256,
		ContentEncoding:     telemetrycontract.TrajectoryContentEncodingGzip,
		IncompleteTail:      seg.IncompleteTail,
		SessionID:           seg.SessionID,
		ArtifactSize:        copyOptionalInt64(seg.ArtifactSize),
		ArtifactSHA256:      seg.ArtifactSHA256,
		SnapshotMethod:      seg.SnapshotMethod,
		UploadSource:        uploadSource,
		ObjectPath:          seg.ObjectPath,
		CommittedAt:         committedAt.UTC().Format(time.RFC3339),
	}
	canonical, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(canonical)
	m.ManifestDigest = hex.EncodeToString(digest[:])
	return json.Marshal(m)
}

func copyOptionalInt64(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func equalOptionalInt64(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func verifyExistingTrajectoryManifest(ctx context.Context, stor storage.Storage, manifestPath string, seg *store.TrajectorySegment, attr *store.RunAttribution) (time.Time, error) {
	rc, _, err := stor.Download(ctx, manifestPath)
	if err != nil {
		return time.Time{}, fmt.Errorf("download existing manifest: %w", err)
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(io.LimitReader(rc, trajectorySegmentRequestMaxBody+1))
	if err != nil {
		return time.Time{}, fmt.Errorf("read existing manifest: %w", err)
	}
	if len(data) > trajectorySegmentRequestMaxBody {
		return time.Time{}, fmt.Errorf("%w: existing manifest exceeds maximum size", errTrajectoryObjectConflict)
	}
	var m telemetrycontract.TrajectorySegmentManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return time.Time{}, fmt.Errorf("%w: parse existing manifest: %w", errTrajectoryObjectConflict, err)
	}
	if m.ProjectID != attr.ProjectID ||
		m.AgentID != attr.AgentID ||
		m.RunID != attr.RunID ||
		m.Harness != seg.Harness ||
		m.NativeRelativePath != seg.NativeRelativePath ||
		m.ArtifactKind != seg.ArtifactKind ||
		m.Generation != seg.Generation ||
		m.ByteStart != seg.ByteStart ||
		m.ByteEnd != seg.ByteEnd ||
		m.RawSHA256 != seg.RawSHA256 ||
		m.CompressedSize != seg.CompressedSize ||
		m.CompressedSHA256 != seg.CompressedSHA256 ||
		m.IncompleteTail != seg.IncompleteTail ||
		m.SessionID != seg.SessionID ||
		!equalOptionalInt64(m.ArtifactSize, seg.ArtifactSize) ||
		m.ArtifactSHA256 != seg.ArtifactSHA256 ||
		m.SnapshotMethod != seg.SnapshotMethod ||
		m.ObjectPath != seg.ObjectPath {
		return time.Time{}, fmt.Errorf("%w: existing manifest identity or hashes do not match segment", errTrajectoryObjectConflict)
	}
	if m.CommittedAt != "" {
		if ts, err := time.Parse(time.RFC3339, m.CommittedAt); err == nil {
			return ts.UTC().Truncate(time.Microsecond), nil
		}
	}
	return time.Time{}, nil
}
