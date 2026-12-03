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

package trajectoryrepair

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

const (
	// MaxManifestBytes bounds the size of a downloaded .manifest.json sidecar.
	MaxManifestBytes = 64 * 1024
)

var (
	// ErrObjectNotFound indicates the raw segment object is absent in storage.
	ErrObjectNotFound = errors.New("segment object not found")
	// ErrObjectConflict indicates a stored segment object or manifest disagrees
	// with the expected segment metadata or hashes.
	ErrObjectConflict = errors.New("segment object content mismatch")
)

type countingReader struct {
	r io.Reader
	n *int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += int64(n)
	return n, err
}

// BuildManifestJSON serializes the Hub-authored manifest for seg and stamps
// manifest_digest as the lowercase hex SHA-256 of the JSON encoding with
// "manifest_digest":"" present (verifiers must blank the field, not omit it).
// Both the object path and the manifest use seg.Harness as the single canonical
// harness source. agent may be nil (for example when rebuilding a manifest for
// a hard-deleted/purged agent), in which case parent_agent_id is empty and
// agent_slug comes from attr.
func BuildManifestJSON(seg *store.TrajectorySegment, attr *store.RunAttribution, agent *store.Agent, committedAt time.Time) ([]byte, error) {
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
		BillingUserID:       copyStringPtr(attr.BillingUserID),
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

// UploadManifest builds and uploads the immutable .manifest.json sidecar with
// IfGenerationMatch=0. If a manifest already exists at manifestPath, it
// verifies that the existing manifest matches seg and attr; a mismatch returns
// an error wrapping ErrObjectConflict.
func UploadManifest(
	ctx context.Context,
	stor storage.Storage,
	manifestPath string,
	seg *store.TrajectorySegment,
	attr *store.RunAttribution,
	agent *store.Agent,
	committedAt time.Time,
) error {
	manifestBytes, err := BuildManifestJSON(seg, attr, agent, committedAt)
	if err != nil {
		return fmt.Errorf("build trajectory segment manifest: %w", err)
	}
	zero := int64(0)
	_, err = stor.Upload(ctx, manifestPath, bytes.NewReader(manifestBytes), storage.UploadOptions{
		ContentType:       "application/json",
		IfGenerationMatch: &zero,
	})
	if errors.Is(err, storage.ErrPreconditionFailed) {
		_, verr := VerifyExistingManifest(ctx, stor, manifestPath, seg, attr)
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

// DownloadAndParseManifest downloads a bounded manifest JSON object from
// storage and parses it into a TrajectorySegmentManifest. Oversized or
// unparseable manifests return an error wrapping ErrObjectConflict.
func DownloadAndParseManifest(ctx context.Context, stor storage.Storage, manifestPath string) (*telemetrycontract.TrajectorySegmentManifest, error) {
	rc, _, err := stor.Download(ctx, manifestPath)
	if err != nil {
		return nil, fmt.Errorf("download existing manifest: %w", err)
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(io.LimitReader(rc, MaxManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read existing manifest: %w", err)
	}
	if len(data) > MaxManifestBytes {
		return nil, fmt.Errorf("%w: existing manifest exceeds maximum size", ErrObjectConflict)
	}
	var m telemetrycontract.TrajectorySegmentManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%w: parse existing manifest: %w", ErrObjectConflict, err)
	}
	return &m, nil
}

// VerifyExistingManifest downloads the manifest at manifestPath and verifies
// that its identity, content hashes, and metadata match seg and attr. Returns
// the manifest's parsed committed_at timestamp (truncated to microseconds) if
// present and valid.
func VerifyExistingManifest(ctx context.Context, stor storage.Storage, manifestPath string, seg *store.TrajectorySegment, attr *store.RunAttribution) (time.Time, error) {
	m, err := DownloadAndParseManifest(ctx, stor, manifestPath)
	if err != nil {
		return time.Time{}, err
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
		return time.Time{}, fmt.Errorf("%w: existing manifest identity or hashes do not match segment", ErrObjectConflict)
	}
	if m.CommittedAt != "" {
		if ts, err := time.Parse(time.RFC3339, m.CommittedAt); err == nil {
			return ts.UTC().Truncate(time.Microsecond), nil
		}
	}
	return time.Time{}, nil
}

// VerifyStoredSegment downloads and verifies the gzipped segment object in
// storage against seg's compressed_size, compressed_sha256, raw byte length
// (byte_end - byte_start), and raw_sha256.
func VerifyStoredSegment(ctx context.Context, stor storage.Storage, seg *store.TrajectorySegment) error {
	obj, err := stor.GetObject(ctx, seg.ObjectPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("%w", ErrObjectNotFound)
		}
		return fmt.Errorf("failed to stat segment object: %w", err)
	}
	if obj.Size != seg.CompressedSize {
		return fmt.Errorf("%w: segment object size %d does not match expected %d", ErrObjectConflict, obj.Size, seg.CompressedSize)
	}

	rc, _, err := stor.Download(ctx, seg.ObjectPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("%w", ErrObjectNotFound)
		}
		return fmt.Errorf("failed to download segment object: %w", err)
	}
	defer func() { _ = rc.Close() }()

	compHash := sha256.New()
	var compLen int64
	compReader := &countingReader{
		r: io.TeeReader(io.LimitReader(rc, seg.CompressedSize+1), compHash),
		n: &compLen,
	}

	gz, err := gzip.NewReader(compReader)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip content: %w", ErrObjectConflict, err)
	}
	defer func() { _ = gz.Close() }()

	expectedRawLen := seg.ByteEnd - seg.ByteStart
	rawHash := sha256.New()
	rawLen, err := io.Copy(rawHash, io.LimitReader(gz, expectedRawLen+1))
	if err != nil {
		return fmt.Errorf("%w: failed to decompress gzip content: %w", ErrObjectConflict, err)
	}
	if rawLen != expectedRawLen {
		return fmt.Errorf("%w: decompressed raw length %d does not match expected %d", ErrObjectConflict, rawLen, expectedRawLen)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("%w: corrupt gzip trailer: %w", ErrObjectConflict, err)
	}
	// Drain any remaining compressed bytes (up to the +1 limit) so compLen and
	// compHash cover the entire stored object without buffering it in memory.
	if _, err := io.Copy(io.Discard, compReader); err != nil {
		return fmt.Errorf("failed to read segment object: %w", err)
	}
	if compLen != seg.CompressedSize {
		return fmt.Errorf("%w: segment object byte length %d does not match expected %d", ErrObjectConflict, compLen, seg.CompressedSize)
	}
	if hex.EncodeToString(compHash.Sum(nil)) != seg.CompressedSHA256 {
		return fmt.Errorf("%w: compressed_sha256 mismatch", ErrObjectConflict)
	}
	if hex.EncodeToString(rawHash.Sum(nil)) != seg.RawSHA256 {
		return fmt.Errorf("%w: raw_sha256 mismatch", ErrObjectConflict)
	}
	return nil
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

func copyStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
