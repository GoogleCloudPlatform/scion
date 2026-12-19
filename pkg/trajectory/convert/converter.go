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

// Package convert defines the whole-run, streaming, deterministic converter
// interface for transforming L0 native harness transcripts into Track 2 L1
// usage records, ATIF-v1.8 steps, and session metadata.
//
// Isolation invariant (AC8): this package and its subpackages must never be
// imported by pkg/hub or pkg/runtimebroker.
package convert

import (
	"context"
	"io"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
)

// Record type constants matching contract v1 §2 (interface_version 1) and
// ATIF-v2.0 (interface_version 2) JSONL framing.
const (
	RecordTypeUsage       = "usage_record"
	RecordTypeATIFStep    = "atif_step"
	RecordTypeATIFV2Step  = "atif_v2_step"
	RecordTypeSessionMeta = "session_meta"
)

// File represents a single L0 native transcript or snapshot artifact streamed
// in byte order.
type File struct {
	// NativeRelativePath is the home-relative path (e.g.
	// ".claude/projects/-workspace/<uuid>.jsonl").
	NativeRelativePath string
	// Kind is the L0 artifact kind ("jsonl_append", "snapshot", or "export").
	// Empty defaults to "jsonl_append" for legacy callers.
	Kind string
	// SnapshotMethod is the capture method for snapshot artifacts
	// ("vacuum_into", "raw_copy_tar", "raw_copy", or "" for non-snapshots).
	SnapshotMethod string
	// Generation is the L0 file generation ordinal (0-based).
	//
	// For whole-file snapshot/export artifacts, the convert job passes up to the
	// latest K complete generations per NativeRelativePath (default K=3) ordered
	// newest-first (descending Generation). Converters must try the newest
	// generation first (falling back to earlier generations only if the newest
	// fails database integrity checks) and must not double-count records across
	// generations of the same artifact. For jsonl_append artifacts, all
	// generations are passed in ascending Generation order.
	Generation int
	// Size is the verified uncompressed byte size of the artifact when known.
	Size int64
	// Reader streams the file's full content in byte order. In production
	// (sciontool internal trajectory-convert and the convjob e2e executor),
	// Reader implements io.ReadSeeker so multi-pass converters can seek back
	// to offset 0 and re-read.
	Reader io.Reader
	// EndOffset is the optional end byte offset in the native file. When <= 0,
	// callers may derive the offset from bytes read.
	EndOffset int64
}

// Input holds the whole-run inputs passed to a Converter.
type Input struct {
	Files          []File
	HarnessVersion string
	RunID          string
	AgentID        string
	// WorkDir is a private, writable, per-run scratch directory the converter
	// may use (for example to unpack raw_copy_tar archives or materialize
	// SQLite snapshot files) under a bounded per-file size limit. It is empty
	// when the run contains no snapshot artifacts.
	WorkDir string
}

// ParseErrorStats summarizes malformed or skipped lines encountered while
// parsing a session.
type ParseErrorStats struct {
	Count      int    `json:"count"`
	FirstError string `json:"first_error,omitempty"`
}

// SessionMeta carries per-session metadata emitted by a Converter.
// Native-line parse errors are reported under Stats["parse_error"] as
// {"count": N, "first_error": "<=256 chars"} rather than a top-level field,
// matching the closed telemetrycontract session_meta allowlist (contract-v3 §E).
type SessionMeta struct {
	SessionID          string         `json:"session_id"`
	NativeRelativePath string         `json:"native_relative_path"`
	Agent              atifv18.Agent  `json:"agent"`
	IsSubagent         bool           `json:"is_subagent"`
	ParentSessionID    *string        `json:"parent_session_id"`
	Stats              map[string]any `json:"stats,omitempty"`
}

// SessionMetaV2 carries per-session metadata emitted by an ATIF-v2.0 Converter
// (interface_version 2).
type SessionMetaV2 struct {
	SessionID          string                         `json:"session_id"`
	TrajectoryID       string                         `json:"trajectory_id"`
	NativeRelativePath string                         `json:"native_relative_path"`
	Agent              atifv2.AgentMetadata           `json:"agent"`
	Environments       []atifv2.EnvironmentDefinition `json:"environments,omitempty"`
	IsSubagent         bool                           `json:"is_subagent"`
	ParentSessionID    *string                        `json:"parent_session_id"`
	Stats              map[string]any                 `json:"stats,omitempty"`
}

// Record is one streamed output record from a Converter.
type Record struct {
	// Type is one of RecordTypeUsage, RecordTypeATIFStep, RecordTypeATIFV2Step,
	// or RecordTypeSessionMeta.
	Type string
	// Usage is populated when Type == RecordTypeUsage.
	Usage *telemetrycontract.UsageRecordInput
	// SessionID identifies the session for Type == RecordTypeATIFStep or
	// Type == RecordTypeATIFV2Step.
	SessionID string
	// TrajectoryID identifies the trajectory for Type == RecordTypeATIFV2Step.
	TrajectoryID string
	// ATIFStep is populated when Type == RecordTypeATIFStep (v1.8).
	ATIFStep *atifv18.Step
	// ATIFV2Step is populated when Type == RecordTypeATIFV2Step (v2.0).
	ATIFV2Step *atifv2.Step
	// SessionMeta is populated when Type == RecordTypeSessionMeta (v1.8).
	SessionMeta *SessionMeta
	// SessionMetaV2 is populated when Type == RecordTypeSessionMeta (v2.0).
	SessionMetaV2 *SessionMetaV2
}

// Converter transforms a run's native L0 transcript files into canonical L1
// usage records, ATIF steps (v1.8 or v2.0), and session metadata.
//
// Implementations must be whole-run, stateless, streaming (bounded memory),
// and deterministic (identical inputs produce byte-identical outputs).
type Converter interface {
	Harness() string
	ParserVersion() string
	ATIFSchemaVersion() string
	Convert(ctx context.Context, in Input, emit func(Record) error) error
}
