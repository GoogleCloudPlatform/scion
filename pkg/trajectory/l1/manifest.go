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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// LabelKV is a single key/value entry in the stamped labels[] array on Tier A
// usage_records rows and Tier B ATIF agent.extra.scion metadata.
type LabelKV struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// FlexibleLabels unmarshals labels_at_launch whether the manifest encoded it as
// a JSON object (map[string]string) or a JSON array ([]LabelKV), sorting entries
// deterministically by (Key, Value).
type FlexibleLabels struct {
	Present bool
	Items   []LabelKV
}

// UnmarshalJSON decodes a null, object, or array representation of labels.
func (f *FlexibleLabels) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		f.Present = false
		f.Items = nil
		return nil
	}
	f.Present = true
	if trimmed[0] == '{' {
		var m map[string]string
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return fmt.Errorf("labels_at_launch map: %w", err)
		}
		items := make([]LabelKV, 0, len(m))
		for k, v := range m {
			items = append(items, LabelKV{Key: k, Value: v})
		}
		sortLabels(items)
		f.Items = items
		return nil
	}
	if trimmed[0] == '[' {
		var items []LabelKV
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return fmt.Errorf("labels_at_launch list: %w", err)
		}
		if items == nil {
			items = []LabelKV{}
		}
		sortLabels(items)
		f.Items = items
		return nil
	}
	return fmt.Errorf("labels_at_launch must be a JSON object, array, or null")
}

func sortLabels(items []LabelKV) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Key != items[j].Key {
			return items[i].Key < items[j].Key
		}
		return items[i].Value < items[j].Value
	})
}

func labelsEqual(a, b FlexibleLabels) bool {
	if a.Present != b.Present {
		return false
	}
	if len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		if a.Items[i] != b.Items[i] {
			return false
		}
	}
	return true
}

// SegmentManifest is the converter job's reader view of a Hub-authored
// .manifest.json sidecar, accepting both schema_version "1" (P5) and "2"
// (P7.1 slice 1c) manifests (contract-v3 §B, §C).
type SegmentManifest struct {
	SchemaVersion      string  `json:"schema_version"`
	HubID              string  `json:"hub_id"`
	OriginHubID        string  `json:"origin_hub_id,omitempty"`
	ProjectID          string  `json:"project_id"`
	AgentID            string  `json:"agent_id"`
	RunID              string  `json:"run_id"`
	Harness            string  `json:"harness"`
	HarnessConfig      string  `json:"harness_config,omitempty"`
	Template           string  `json:"template,omitempty"`
	BillingUserID      *string `json:"billing_user_id,omitempty"`
	NativeRelativePath string  `json:"native_relative_path"`
	ArtifactKind       string  `json:"artifact_kind"`
	Generation         int     `json:"generation"`
	ByteStart          int64   `json:"byte_start"`
	ByteEnd            int64   `json:"byte_end"`
	RawSHA256          string  `json:"raw_sha256"`
	CompressedSize     int64   `json:"compressed_size"`
	CompressedSHA256   string  `json:"compressed_sha256"`
	ContentEncoding    string  `json:"content_encoding"`
	IncompleteTail     bool    `json:"incomplete_tail"`
	SessionID          string  `json:"session_id,omitempty"`
	ArtifactSize       *int64  `json:"artifact_size,omitempty"`
	ArtifactSHA256     string  `json:"artifact_sha256,omitempty"`
	SnapshotMethod     string  `json:"snapshot_method,omitempty"`
	ObjectPath         string  `json:"object_path"`
	CommittedAt        string  `json:"committed_at"`
	ManifestDigest     string  `json:"manifest_digest"`

	// Manifest v2 additive fields (contract-v3 §B). Nil/absent on v1 manifests.
	LaunchID            *string        `json:"launch_id,omitempty"`
	AgentSlug           *string        `json:"agent_slug,omitempty"`
	ParentAgentID       *string        `json:"parent_agent_id,omitempty"`
	HarnessConfigDigest *string        `json:"harness_config_digest,omitempty"`
	TemplateDigest      *string        `json:"template_digest,omitempty"`
	LabelsAtLaunch      FlexibleLabels `json:"labels_at_launch,omitempty"`
	HarnessVersion      *string        `json:"harness_version,omitempty"`
	UploadSource        *string        `json:"upload_source,omitempty"`
}

// CommittedAtTime parses the manifest's RFC3339 committed_at timestamp.
func (m SegmentManifest) CommittedAtTime() (time.Time, error) {
	if m.CommittedAt == "" {
		return time.Time{}, errors.New("manifest missing committed_at")
	}
	t, err := time.Parse(time.RFC3339Nano, m.CommittedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse committed_at %q: %w", m.CommittedAt, err)
	}
	return t.UTC(), nil
}

// IsV1 reports whether the manifest lacks v2 attribution fields.
func (m SegmentManifest) IsV1() bool {
	return m.SchemaVersion == "" || m.SchemaVersion == "1"
}

// RunAttribution holds the resolved attribution dimensions for a run, taken
// from its earliest manifest, plus disagreement and completeness counts
// (contract-v3 §C).
type RunAttribution struct {
	HubID               string
	OriginHubID         string
	ProjectID           string
	BillingUserID       *string
	AgentID             string
	AgentSlug           *string
	ParentAgentID       *string
	RunID               string
	LaunchID            *string
	Harness             string
	HarnessVersion      string
	HarnessConfig       string
	HarnessConfigDigest *string
	Template            string
	TemplateDigest      *string
	LabelsPresent       bool
	Labels              []LabelKV

	Conflicts  int
	Incomplete bool
}

// ResolveRunAttribution resolves attribution dimensions from the earliest
// manifest in manifests (ordered by committed_at, tie-broken by
// (native_relative_path, generation, byte_start)). Fill-once digest fields
// (template_digest and harness_config_digest) treat nil -> set across v2+
// manifests as a late fill, preferring the first non-nil value without
// counting a conflict; disagreeing non-nil values or set -> nil regressions
// count as conflicts. Disagreements between the earliest manifest and
// subsequent manifests on other fields are counted in Conflicts; v1 manifests
// set Incomplete = true.
func ResolveRunAttribution(manifests []SegmentManifest) (RunAttribution, error) {
	if len(manifests) == 0 {
		return RunAttribution{}, errors.New("cannot resolve attribution from empty manifest list")
	}

	type indexed struct {
		m  SegmentManifest
		ts time.Time
	}
	ordered := make([]indexed, len(manifests))
	for i, m := range manifests {
		ts, err := m.CommittedAtTime()
		if err != nil {
			return RunAttribution{}, fmt.Errorf("manifest %d (%s): %w", i, m.ObjectPath, err)
		}
		ordered[i] = indexed{m: m, ts: ts}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].ts.Equal(ordered[j].ts) {
			return ordered[i].ts.Before(ordered[j].ts)
		}
		a, b := ordered[i].m, ordered[j].m
		if a.NativeRelativePath != b.NativeRelativePath {
			return a.NativeRelativePath < b.NativeRelativePath
		}
		if a.Generation != b.Generation {
			return a.Generation < b.Generation
		}
		return a.ByteStart < b.ByteStart
	})

	first := ordered[0].m
	originHubID := first.OriginHubID
	if originHubID == "" {
		originHubID = first.HubID
	}

	// harness_version is self-reported and can be absent on early segments;
	// take the first non-empty value across manifests in canonical snapshot
	// order (native_relative_path, generation, byte_start).
	snapshotOrder := make([]SegmentManifest, len(manifests))
	copy(snapshotOrder, manifests)
	sort.Slice(snapshotOrder, func(i, j int) bool {
		a, b := snapshotOrder[i], snapshotOrder[j]
		if a.NativeRelativePath != b.NativeRelativePath {
			return a.NativeRelativePath < b.NativeRelativePath
		}
		if a.Generation != b.Generation {
			return a.Generation < b.Generation
		}
		return a.ByteStart < b.ByteStart
	})
	var harnessVersion string
	for _, m := range snapshotOrder {
		if m.HarnessVersion != nil && strings.TrimSpace(*m.HarnessVersion) != "" {
			harnessVersion = *m.HarnessVersion
			break
		}
	}

	var labelsCopy []LabelKV
	if first.LabelsAtLaunch.Present {
		labelsCopy = make([]LabelKV, len(first.LabelsAtLaunch.Items))
		copy(labelsCopy, first.LabelsAtLaunch.Items)
	}

	attr := RunAttribution{
		HubID:               first.HubID,
		OriginHubID:         originHubID,
		ProjectID:           first.ProjectID,
		BillingUserID:       cloneStringPtr(first.BillingUserID),
		AgentID:             first.AgentID,
		AgentSlug:           cloneStringPtr(first.AgentSlug),
		ParentAgentID:       cloneStringPtr(first.ParentAgentID),
		RunID:               first.RunID,
		LaunchID:            cloneStringPtr(first.LaunchID),
		Harness:             first.Harness,
		HarnessVersion:      harnessVersion,
		HarnessConfig:       first.HarnessConfig,
		HarnessConfigDigest: cloneStringPtr(first.HarnessConfigDigest),
		Template:            first.Template,
		TemplateDigest:      cloneStringPtr(first.TemplateDigest),
		LabelsPresent:       first.LabelsAtLaunch.Present,
		Labels:              labelsCopy,
		Incomplete:          first.IsV1(),
	}

	for _, item := range ordered[1:] {
		m := item.m
		mOrigin := m.OriginHubID
		if mOrigin == "" {
			mOrigin = m.HubID
		}
		if m.HubID != first.HubID {
			attr.Conflicts++
		}
		if mOrigin != originHubID {
			attr.Conflicts++
		}
		if m.ProjectID != first.ProjectID {
			attr.Conflicts++
		}
		if !stringPtrEqual(m.BillingUserID, first.BillingUserID) {
			attr.Conflicts++
		}
		if m.AgentID != first.AgentID {
			attr.Conflicts++
		}
		if m.RunID != first.RunID {
			attr.Conflicts++
		}
		if m.Harness != first.Harness {
			attr.Conflicts++
		}
		if m.HarnessConfig != first.HarnessConfig {
			attr.Conflicts++
		}
		if m.Template != first.Template {
			attr.Conflicts++
		}
		// Compare v2-only attribution fields only when both manifests are v2+,
		// so a mixed v1/v2 run does not count nil-versus-set v2 fields as
		// conflicts and Incomplete is derived strictly from the earliest manifest.
		if !first.IsV1() && !m.IsV1() {
			if !stringPtrEqual(m.AgentSlug, first.AgentSlug) {
				attr.Conflicts++
			}
			if !stringPtrEqual(m.ParentAgentID, first.ParentAgentID) {
				attr.Conflicts++
			}
			if !stringPtrEqual(m.LaunchID, first.LaunchID) {
				attr.Conflicts++
			}
			if mergeFillOnceDigest(&attr.HarnessConfigDigest, m.HarnessConfigDigest) {
				attr.Conflicts++
			}
			if mergeFillOnceDigest(&attr.TemplateDigest, m.TemplateDigest) {
				attr.Conflicts++
			}
			if !labelsEqual(m.LabelsAtLaunch, first.LabelsAtLaunch) {
				attr.Conflicts++
			}
			if m.HarnessVersion != nil && strings.TrimSpace(*m.HarnessVersion) != "" && harnessVersion != "" && *m.HarnessVersion != harnessVersion {
				attr.Conflicts++
			}
		}
	}

	return attr, nil
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func stringPtrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// mergeFillOnceDigest resolves a fill-once digest field across v2+ manifests
// in committed_at order. A nil -> set transition is treated as a late fill
// (adopting the first non-nil value with no conflict), while a disagreeing
// non-nil value or a set -> nil regression is reported as a conflict.
func mergeFillOnceDigest(dst **string, candidate *string) (conflict bool) {
	if *dst == nil {
		if candidate != nil {
			*dst = cloneStringPtr(candidate)
		}
		return false
	}
	return candidate == nil || *candidate != **dst
}
