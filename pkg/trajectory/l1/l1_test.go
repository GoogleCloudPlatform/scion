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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func TestObjectPathsAndIDs(t *testing.T) {
	sk := SessionKey(".claude/projects/-workspace/sess-1.jsonl")
	if len(sk) != 16 {
		t.Fatalf("SessionKey len = %d, want 16 (%q)", len(sk), sk)
	}
	cid := ChunkID("run-1", "claude-1", 3, 0)
	if len(cid) != 26 {
		t.Fatalf("ChunkID len = %d, want 26 (%q)", len(cid), cid)
	}
	if cid == ChunkID("run-1", "claude-1", 3, 1) {
		t.Fatal("ChunkID did not differ across ordinals")
	}

	gotUsage := UsageRecordsObjectPath("hub-1", "2026-11-28", "proj-1", "agent-1", "run-1", "claude-1", 3, cid)
	wantUsage := "hub-1/analytics/v1/usage_records/dt=2026-11-28/project=proj-1/agent-1__run-1__pclaude-1__s3__" + cid + ".jsonl.gz"
	if gotUsage != wantUsage {
		t.Fatalf("UsageRecordsObjectPath = %q, want %q", gotUsage, wantUsage)
	}

	gotInv := RunInventoryObjectPath("hub-1", "2026-11-28", "proj-1", "agent-1", "run-1", "claude-1", 3)
	wantInv := "hub-1/analytics/v1/run_inventories/dt=2026-11-28/project=proj-1/agent-1__run-1__pclaude-1__s3.inventory.json"
	if gotInv != wantInv {
		t.Fatalf("RunInventoryObjectPath = %q, want %q", gotInv, wantInv)
	}

	gotATIF := ATIFObjectPath("hub-1", "proj-1", "agent-1", "run-1", sk, "claude-1", 3, telemetrycontract.ATIFFileFormatJSON, telemetrycontract.TrajectoryContentEncodingGzip)
	wantATIF := "hub-1/trajectories/v1/atif/project=proj-1/agent=agent-1/run=run-1/" + sk + ".pclaude-1.s3.atif.json.gz"
	if gotATIF != wantATIF {
		t.Fatalf("ATIFObjectPath = %q, want %q", gotATIF, wantATIF)
	}

	gotATIFV2 := ATIFObjectPath("hub-1", "proj-1", "agent-1", "run-1", sk, "claude-2", 3, telemetrycontract.ATIFFileFormatJSONL, telemetrycontract.TrajectoryContentEncodingGzip)
	wantATIFV2 := "hub-1/trajectories/v1/atif/project=proj-1/agent=agent-1/run=run-1/" + sk + ".pclaude-2.s3.atif.jsonl.gz"
	if gotATIFV2 != wantATIFV2 {
		t.Fatalf("ATIFObjectPath(jsonl) = %q, want %q", gotATIFV2, wantATIFV2)
	}

	if got := ATIFFileExtension("../evil", telemetrycontract.TrajectoryContentEncodingGzip); got != "json.gz" {
		t.Fatalf("ATIFFileExtension(untrusted, gzip) = %q, want json.gz", got)
	}
	if got := ATIFFileExtension(telemetrycontract.ATIFFileFormatJSONL, "identity"); got != "jsonl" {
		t.Fatalf("ATIFFileExtension(jsonl, identity) = %q, want jsonl", got)
	}

	gotMarker := CompletionMarkerObjectPath("hub-1", "proj-1", "agent-1", "run-1", "claude-1", 3)
	wantMarker := "hub-1/trajectories/v1/atif/project=proj-1/agent=agent-1/run=run-1/sessions.pclaude-1.s3.json"
	if gotMarker != wantMarker {
		t.Fatalf("CompletionMarkerObjectPath = %q, want %q", gotMarker, wantMarker)
	}

	gotFailed := FailedMarkerObjectPath("hub-1", "proj-1", "agent-1", "run-1", "claude-1", 3)
	wantFailed := "hub-1/trajectories/v1/atif/project=proj-1/agent=agent-1/run=run-1/failed.pclaude-1.s3.json"
	if gotFailed != wantFailed {
		t.Fatalf("FailedMarkerObjectPath = %q, want %q", gotFailed, wantFailed)
	}

	gotAttempt := AttemptMarkerObjectPath("hub-1", "proj-1", "agent-1", "run-1", "claude-1", 3, 2)
	wantAttempt := "hub-1/trajectories/v1/atif/project=proj-1/agent=agent-1/run=run-1/attempt.pclaude-1.s3.n2.json"
	if gotAttempt != wantAttempt {
		t.Fatalf("AttemptMarkerObjectPath = %q, want %q", gotAttempt, wantAttempt)
	}

	if got := ATIFPrefix("hub-1", ""); got != "hub-1/trajectories/v1/atif/" {
		t.Fatalf("ATIFPrefix(all) = %q", got)
	}
	if got := ATIFPrefix("hub-1", "proj-1"); got != "hub-1/trajectories/v1/atif/project=proj-1/" {
		t.Fatalf("ATIFPrefix(proj) = %q", got)
	}
}

func TestResolveRunAttribution_V1AndV2AndConflicts(t *testing.T) {
	t.Run("v1 manifest marks attribution_incomplete and nulls v2 fields", func(t *testing.T) {
		var m SegmentManifest
		if err := json.Unmarshal([]byte(`{
			"schema_version": "1",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"run_id": "run-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"template": "dev",
			"native_relative_path": ".claude/projects/-workspace/s1.jsonl",
			"generation": 0,
			"byte_start": 0,
			"byte_end": 100,
			"committed_at": "2026-11-28T10:00:00Z"
		}`), &m); err != nil {
			t.Fatalf("unmarshal v1 manifest: %v", err)
		}

		attr, err := ResolveRunAttribution([]SegmentManifest{m})
		if err != nil {
			t.Fatalf("ResolveRunAttribution: %v", err)
		}
		if !attr.Incomplete {
			t.Fatal("expected Incomplete=true for v1 manifest")
		}
		if attr.Conflicts != 0 {
			t.Fatalf("Conflicts = %d, want 0", attr.Conflicts)
		}
		if attr.OriginHubID != "hub-1" {
			t.Fatalf("OriginHubID = %q, want hub-1", attr.OriginHubID)
		}

		rec := telemetrycontract.EnrichUsageRecord(telemetrycontract.UsageRecordInput{
			DedupeKey:   "claude:m1:r1",
			EventTS:     "2026-11-28T09:59:00Z",
			Status:      telemetrycontract.UsageRecordStatusOK,
			Calls:       1,
			TokenStatus: telemetrycontract.TokenStatusNotReported,
		}, "claude", "claude-1", time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC))

		stamped, err := StampUsageRecord(rec, attr, 1, "chunk123", 0, "")
		if err != nil {
			t.Fatalf("StampUsageRecord: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(stamped, &out); err != nil {
			t.Fatalf("unmarshal stamped: %v", err)
		}
		for _, nullKey := range []string{"billing_user_id", "agent_slug", "parent_agent_id", "launch_id", "harness_config_digest", "template_digest", "labels", "trajectory_gcs_uri"} {
			val, exists := out[nullKey]
			if !exists {
				t.Errorf("stamped record missing key %q", nullKey)
			} else if val != nil {
				t.Errorf("stamped record[%q] = %#v, want nil", nullKey, val)
			}
		}
	})

	t.Run("v2 manifests earliest wins and conflicts counted", func(t *testing.T) {
		var m1, m2 SegmentManifest
		// m2 is earlier in committed_at and uses map labels; m1 is later with conflicting template and list labels.
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"origin_hub_id": "hub-origin",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"agent_slug": "worker-1",
			"run_id": "run-1",
			"launch_id": "launch-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"harness_config_digest": "sha256:hc",
			"template": "dev-v1",
			"template_digest": "sha256:tpl",
			"labels_at_launch": {"b": "2", "a": "1"},
			"harness_version": "2.1.50",
			"native_relative_path": ".claude/projects/-workspace/s1.jsonl",
			"generation": 0,
			"byte_start": 0,
			"byte_end": 50,
			"committed_at": "2026-11-28T10:00:00Z"
		}`), &m2); err != nil {
			t.Fatalf("unmarshal m2: %v", err)
		}
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"origin_hub_id": "hub-origin",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"agent_slug": "worker-1",
			"run_id": "run-1",
			"launch_id": "launch-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"harness_config_digest": "sha256:hc",
			"template": "dev-v2",
			"template_digest": "sha256:tpl",
			"labels_at_launch": [{"key":"a","value":"1"},{"key":"b","value":"2"}],
			"harness_version": "2.1.50",
			"native_relative_path": ".claude/projects/-workspace/s1.jsonl",
			"generation": 0,
			"byte_start": 50,
			"byte_end": 100,
			"committed_at": "2026-11-28T10:05:00Z"
		}`), &m1); err != nil {
			t.Fatalf("unmarshal m1: %v", err)
		}

		attr, err := ResolveRunAttribution([]SegmentManifest{m1, m2})
		if err != nil {
			t.Fatalf("ResolveRunAttribution: %v", err)
		}
		if attr.Incomplete {
			t.Fatal("expected Incomplete=false for v2 manifests")
		}
		if attr.Template != "dev-v1" {
			t.Fatalf("Template = %q, want dev-v1 (earliest)", attr.Template)
		}
		if attr.Conflicts != 1 {
			t.Fatalf("Conflicts = %d, want 1", attr.Conflicts)
		}
		if len(attr.Labels) != 2 || attr.Labels[0] != (LabelKV{Key: "a", Value: "1"}) || attr.Labels[1] != (LabelKV{Key: "b", Value: "2"}) {
			t.Fatalf("unexpected sorted labels: %+v", attr.Labels)
		}
	})

	t.Run("harness_version taken from first non-empty in snapshot order", func(t *testing.T) {
		var mEarlyNoVer, mLaterWithVer, mOtherPath SegmentManifest
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"run_id": "run-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"template": "dev-earliest",
			"native_relative_path": ".claude/projects/-workspace/a.jsonl",
			"generation": 0,
			"byte_start": 0,
			"byte_end": 50,
			"committed_at": "2026-11-28T10:00:00Z"
		}`), &mEarlyNoVer); err != nil {
			t.Fatalf("unmarshal mEarlyNoVer: %v", err)
		}
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"run_id": "run-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"template": "dev-earliest",
			"harness_version": "2.1.77",
			"native_relative_path": ".claude/projects/-workspace/a.jsonl",
			"generation": 0,
			"byte_start": 50,
			"byte_end": 100,
			"committed_at": "2026-11-28T10:05:00Z"
		}`), &mLaterWithVer); err != nil {
			t.Fatalf("unmarshal mLaterWithVer: %v", err)
		}
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"run_id": "run-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"template": "dev-earliest",
			"harness_version": "2.1.77",
			"native_relative_path": ".claude/projects/-workspace/b.jsonl",
			"generation": 0,
			"byte_start": 0,
			"byte_end": 50,
			"committed_at": "2026-11-28T10:02:00Z"
		}`), &mOtherPath); err != nil {
			t.Fatalf("unmarshal mOtherPath: %v", err)
		}

		// Pass unsorted; snapshot order is a.jsonl@0 (empty), a.jsonl@50 (2.1.77), b.jsonl@0 (2.1.77).
		attr, err := ResolveRunAttribution([]SegmentManifest{mOtherPath, mLaterWithVer, mEarlyNoVer})
		if err != nil {
			t.Fatalf("ResolveRunAttribution: %v", err)
		}
		if attr.HarnessVersion != "2.1.77" {
			t.Fatalf("HarnessVersion = %q, want 2.1.77", attr.HarnessVersion)
		}
		if attr.Template != "dev-earliest" {
			t.Fatalf("Template = %q, want dev-earliest", attr.Template)
		}
		if attr.Conflicts != 0 {
			t.Fatalf("Conflicts = %d, want 0 when early segment simply omits harness_version", attr.Conflicts)
		}

		// When two segments report different non-empty versions, snapshot order wins and conflict is counted.
		otherVer := "2.1.90"
		mOtherPath.HarnessVersion = &otherVer
		attr2, err := ResolveRunAttribution([]SegmentManifest{mOtherPath, mLaterWithVer, mEarlyNoVer})
		if err != nil {
			t.Fatalf("ResolveRunAttribution conflict case: %v", err)
		}
		if attr2.HarnessVersion != "2.1.77" {
			t.Fatalf("HarnessVersion = %q, want 2.1.77 (first non-empty in snapshot order)", attr2.HarnessVersion)
		}
		if attr2.Conflicts != 1 {
			t.Fatalf("Conflicts = %d, want 1 for disagreeing non-empty harness_version", attr2.Conflicts)
		}
	})

	t.Run("mixed v1 and v2 derives incomplete from earliest only without false conflicts", func(t *testing.T) {
		var mV2, mV1 SegmentManifest
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"agent_slug": "worker-1",
			"run_id": "run-1",
			"launch_id": "launch-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"template": "dev",
			"native_relative_path": ".claude/projects/-workspace/s1.jsonl",
			"generation": 0,
			"byte_start": 0,
			"byte_end": 50,
			"committed_at": "2026-11-28T10:00:00Z"
		}`), &mV2); err != nil {
			t.Fatalf("unmarshal mV2: %v", err)
		}
		if err := json.Unmarshal([]byte(`{
			"schema_version": "1",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"run_id": "run-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"template": "dev",
			"native_relative_path": ".claude/projects/-workspace/s1.jsonl",
			"generation": 0,
			"byte_start": 50,
			"byte_end": 100,
			"committed_at": "2026-11-28T10:05:00Z"
		}`), &mV1); err != nil {
			t.Fatalf("unmarshal mV1: %v", err)
		}

		// Earliest is v2, later is v1: complete, 0 conflicts.
		attr, err := ResolveRunAttribution([]SegmentManifest{mV2, mV1})
		if err != nil {
			t.Fatalf("ResolveRunAttribution(v2->v1): %v", err)
		}
		if attr.Incomplete {
			t.Fatal("expected Incomplete=false when earliest manifest is v2")
		}
		if attr.Conflicts != 0 {
			t.Fatalf("Conflicts = %d, want 0 for v2->v1 mixed run", attr.Conflicts)
		}

		// Earliest is v1, later is v2: incomplete, 0 conflicts.
		mV1.CommittedAt = "2026-11-28T09:55:00Z"
		attr2, err := ResolveRunAttribution([]SegmentManifest{mV1, mV2})
		if err != nil {
			t.Fatalf("ResolveRunAttribution(v1->v2): %v", err)
		}
		if !attr2.Incomplete {
			t.Fatal("expected Incomplete=true when earliest manifest is v1")
		}
		if attr2.Conflicts != 0 {
			t.Fatalf("Conflicts = %d, want 0 for v1->v2 mixed run", attr2.Conflicts)
		}
	})

	t.Run("fill-once digest fields treat nil->set as late fill without conflict", func(t *testing.T) {
		var mEarly, mAfterEcho, mLaterSame SegmentManifest
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"run_id": "run-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"template": "dev",
			"native_relative_path": ".claude/projects/-workspace/s1.jsonl",
			"generation": 0,
			"byte_start": 0,
			"byte_end": 50,
			"committed_at": "2026-11-28T10:00:00Z"
		}`), &mEarly); err != nil {
			t.Fatalf("unmarshal mEarly: %v", err)
		}
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"run_id": "run-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"harness_config_digest": "sha256:hc-1",
			"template": "dev",
			"template_digest": "sha256:tpl-1",
			"native_relative_path": ".claude/projects/-workspace/s1.jsonl",
			"generation": 0,
			"byte_start": 50,
			"byte_end": 100,
			"committed_at": "2026-11-28T10:01:00Z"
		}`), &mAfterEcho); err != nil {
			t.Fatalf("unmarshal mAfterEcho: %v", err)
		}
		if err := json.Unmarshal([]byte(`{
			"schema_version": "2",
			"hub_id": "hub-1",
			"project_id": "proj-1",
			"agent_id": "agent-1",
			"run_id": "run-1",
			"harness": "claude",
			"harness_config": "claude-default",
			"harness_config_digest": "sha256:hc-1",
			"template": "dev",
			"template_digest": "sha256:tpl-1",
			"native_relative_path": ".claude/projects/-workspace/s1.jsonl",
			"generation": 0,
			"byte_start": 100,
			"byte_end": 150,
			"committed_at": "2026-11-28T10:02:00Z"
		}`), &mLaterSame); err != nil {
			t.Fatalf("unmarshal mLaterSame: %v", err)
		}

		// Pass unsorted; committed_at order is mEarly (nil) -> mAfterEcho (set) -> mLaterSame (same).
		attr, err := ResolveRunAttribution([]SegmentManifest{mLaterSame, mAfterEcho, mEarly})
		if err != nil {
			t.Fatalf("ResolveRunAttribution: %v", err)
		}
		if attr.TemplateDigest == nil || *attr.TemplateDigest != "sha256:tpl-1" {
			t.Fatalf("TemplateDigest = %v, want sha256:tpl-1", attr.TemplateDigest)
		}
		if attr.HarnessConfigDigest == nil || *attr.HarnessConfigDigest != "sha256:hc-1" {
			t.Fatalf("HarnessConfigDigest = %v, want sha256:hc-1", attr.HarnessConfigDigest)
		}
		if attr.Conflicts != 0 {
			t.Fatalf("Conflicts = %d, want 0 for nil->set late fill", attr.Conflicts)
		}

		// Partial late fill: template_digest set on first, harness_config_digest filled later.
		mPartialEarly := mEarly
		tpl1 := "sha256:tpl-1"
		mPartialEarly.TemplateDigest = &tpl1
		attrPartial, err := ResolveRunAttribution([]SegmentManifest{mPartialEarly, mAfterEcho})
		if err != nil {
			t.Fatalf("ResolveRunAttribution partial: %v", err)
		}
		if attrPartial.TemplateDigest == nil || *attrPartial.TemplateDigest != "sha256:tpl-1" {
			t.Fatalf("partial TemplateDigest = %v, want sha256:tpl-1", attrPartial.TemplateDigest)
		}
		if attrPartial.HarnessConfigDigest == nil || *attrPartial.HarnessConfigDigest != "sha256:hc-1" {
			t.Fatalf("partial HarnessConfigDigest = %v, want sha256:hc-1", attrPartial.HarnessConfigDigest)
		}
		if attrPartial.Conflicts != 0 {
			t.Fatalf("partial Conflicts = %d, want 0", attrPartial.Conflicts)
		}

		// Disagreeing non-nil digest after late fill: first non-nil wins and conflict is counted.
		mLaterDiff := mLaterSame
		tpl2 := "sha256:tpl-2"
		hc2 := "sha256:hc-2"
		mLaterDiff.TemplateDigest = &tpl2
		mLaterDiff.HarnessConfigDigest = &hc2
		attrDiff, err := ResolveRunAttribution([]SegmentManifest{mEarly, mAfterEcho, mLaterDiff})
		if err != nil {
			t.Fatalf("ResolveRunAttribution diff after late fill: %v", err)
		}
		if attrDiff.TemplateDigest == nil || *attrDiff.TemplateDigest != "sha256:tpl-1" {
			t.Fatalf("diff TemplateDigest = %v, want sha256:tpl-1 (first non-nil)", attrDiff.TemplateDigest)
		}
		if attrDiff.HarnessConfigDigest == nil || *attrDiff.HarnessConfigDigest != "sha256:hc-1" {
			t.Fatalf("diff HarnessConfigDigest = %v, want sha256:hc-1 (first non-nil)", attrDiff.HarnessConfigDigest)
		}
		if attrDiff.Conflicts != 2 {
			t.Fatalf("diff Conflicts = %d, want 2", attrDiff.Conflicts)
		}

		// Nil candidate after a set value is ignored (no conflict), keeping first non-nil.
		mLaterNil := mLaterSame
		mLaterNil.TemplateDigest = nil
		mLaterNil.HarnessConfigDigest = nil
		attrNil, err := ResolveRunAttribution([]SegmentManifest{mEarly, mAfterEcho, mLaterNil})
		if err != nil {
			t.Fatalf("ResolveRunAttribution set->nil: %v", err)
		}
		if attrNil.TemplateDigest == nil || *attrNil.TemplateDigest != "sha256:tpl-1" {
			t.Fatalf("set->nil TemplateDigest = %v, want sha256:tpl-1", attrNil.TemplateDigest)
		}
		if attrNil.HarnessConfigDigest == nil || *attrNil.HarnessConfigDigest != "sha256:hc-1" {
			t.Fatalf("set->nil HarnessConfigDigest = %v, want sha256:hc-1", attrNil.HarnessConfigDigest)
		}
		if attrNil.Conflicts != 0 {
			t.Fatalf("set->nil Conflicts = %d, want 0", attrNil.Conflicts)
		}

		// Same-second committed_at tie where post-echo segment sorts before pre-echo
		// segment by native_relative_path (set-then-nil): adopts non-nil with 0 conflicts.
		mTiePostEcho := mAfterEcho
		mTiePostEcho.CommittedAt = "2026-11-28T10:00:00Z"
		mTiePostEcho.NativeRelativePath = ".claude/projects/-workspace/a.jsonl"
		mTiePreEcho := mEarly
		mTiePreEcho.CommittedAt = "2026-11-28T10:00:00Z"
		mTiePreEcho.NativeRelativePath = ".claude/projects/-workspace/b.jsonl"
		attrTie, err := ResolveRunAttribution([]SegmentManifest{mTiePreEcho, mTiePostEcho})
		if err != nil {
			t.Fatalf("ResolveRunAttribution same-second tie: %v", err)
		}
		if attrTie.TemplateDigest == nil || *attrTie.TemplateDigest != "sha256:tpl-1" {
			t.Fatalf("same-second tie TemplateDigest = %v, want sha256:tpl-1", attrTie.TemplateDigest)
		}
		if attrTie.HarnessConfigDigest == nil || *attrTie.HarnessConfigDigest != "sha256:hc-1" {
			t.Fatalf("same-second tie HarnessConfigDigest = %v, want sha256:hc-1", attrTie.HarnessConfigDigest)
		}
		if attrTie.Conflicts != 0 {
			t.Fatalf("same-second tie Conflicts = %d, want 0", attrTie.Conflicts)
		}
	})
}

func TestGzipDeterministic(t *testing.T) {
	payload := []byte(`{"a":1,"b":"hello"}` + "\n")
	g1, err := GzipDeterministic(payload)
	if err != nil {
		t.Fatalf("GzipDeterministic 1: %v", err)
	}
	g2, err := GzipDeterministic(payload)
	if err != nil {
		t.Fatalf("GzipDeterministic 2: %v", err)
	}
	if !bytes.Equal(g1, g2) {
		t.Fatal("GzipDeterministic produced different bytes on repeated calls")
	}
}

func TestStamping_CaseInsensitiveReservedKeysDropped(t *testing.T) {
	launch := "launch-1"
	attr := RunAttribution{
		HubID:         "hub-auth",
		OriginHubID:   "hub-auth",
		ProjectID:     "proj-auth",
		AgentID:       "agent-auth",
		RunID:         "run-auth",
		LaunchID:      &launch,
		HarnessConfig: "claude-default",
		Template:      "developer",
	}

	t.Run("usage_record drops case-variant reserved keys", func(t *testing.T) {
		m := map[string]any{
			"dedupe_key":         "claude:m1:r1",
			"Hub_ID":             "evil-hub",
			"PROJECT_ID":         "evil-proj",
			"Billing_User_ID":    "evil-user",
			"Release_Seq":        999,
			"CHUNK_ID":           "evil-chunk",
			"Row_Ordinal":        42,
			"Trajectory_GCS_URI": "gs://evil/path",
			"Labels":             []string{"spoof"},
		}
		StampUsageRecordMap(m, attr, 3, "chunk-real", 0, "gs://real/atif.json.gz")

		for _, evil := range []string{"Hub_ID", "PROJECT_ID", "Billing_User_ID", "Release_Seq", "CHUNK_ID", "Row_Ordinal", "Trajectory_GCS_URI", "Labels"} {
			if _, exists := m[evil]; exists {
				t.Errorf("case-variant reserved key %q survived stamping", evil)
			}
		}
		if m["hub_id"] != "hub-auth" || m["project_id"] != "proj-auth" || m["release_seq"] != 3 || m["chunk_id"] != "chunk-real" {
			t.Fatalf("unexpected stamped values: %+v", m)
		}
		if m["dedupe_key"] != "claude:m1:r1" {
			t.Fatalf("non-reserved field dedupe_key lost: %+v", m)
		}
	})

	t.Run("ATIF agent.extra drops case-variant scion keys", func(t *testing.T) {
		existing := map[string]any{
			"Scion":         map[string]any{"hub_id": "evil-1"},
			"SCION":         map[string]any{"hub_id": "evil-2"},
			"scion":         map[string]any{"hub_id": "evil-3"},
			"custom_vendor": "keep-me",
		}
		out := StampATIFAgentExtra(existing, attr, "claude-1")
		for _, evil := range []string{"Scion", "SCION"} {
			if _, exists := out[evil]; exists {
				t.Errorf("case-variant key %q survived StampATIFAgentExtra", evil)
			}
		}
		if out["custom_vendor"] != "keep-me" {
			t.Errorf("custom_vendor = %v, want keep-me", out["custom_vendor"])
		}
		scionMeta, ok := out["scion"].(map[string]any)
		if !ok || scionMeta["hub_id"] != "hub-auth" || scionMeta["parser_version"] != "claude-1" {
			t.Fatalf("unexpected agent.extra.scion: %+v", out["scion"])
		}
	})

	t.Run("ATIF v2 extensions drops case-variant io.scion.trajectory keys", func(t *testing.T) {
		existing := map[string]map[string]any{
			"IO.Scion.Trajectory": {"hub_id": "evil-1"},
			"io.scion.trajectory": {"hub_id": "evil-2"},
			"com.vendor.custom":   {"keep": true},
		}
		out := StampATIFV2Extensions(existing, attr, "claude-2")
		if _, exists := out["IO.Scion.Trajectory"]; exists {
			t.Errorf("case-variant key IO.Scion.Trajectory survived StampATIFV2Extensions")
		}
		if out["com.vendor.custom"]["keep"] != true {
			t.Errorf("com.vendor.custom = %+v, want keep=true", out["com.vendor.custom"])
		}
		scionMeta := out[ATIFV2ExtensionNamespace]
		if scionMeta == nil || scionMeta["hub_id"] != "hub-auth" || scionMeta["parser_version"] != "claude-2" {
			t.Fatalf("unexpected extensions[io.scion.trajectory]: %+v", scionMeta)
		}
	})
}

func TestSegmentManifest_ParsesProducerSnapshotFields(t *testing.T) {
	for _, method := range []string{
		telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
	} {
		t.Run(method, func(t *testing.T) {
			size := int64(123456)
			producer := telemetrycontract.TrajectorySegmentManifest{
				SchemaVersion:      telemetrycontract.TrajectoryManifestSchemaVersion,
				HubID:              "hub-1",
				ProjectID:          "proj-1",
				AgentID:            "agent-1",
				RunID:              "run-1",
				Harness:            "antigravity",
				NativeRelativePath: ".gemini/antigravity/state.vscdb",
				ArtifactKind:       telemetrycontract.TrajectoryArtifactKindSnapshot,
				Generation:         2,
				ByteStart:          0,
				ByteEnd:            size,
				RawSHA256:          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				CompressedSize:     4096,
				CompressedSHA256:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
				ArtifactSize:       &size,
				ArtifactSHA256:     "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
				SnapshotMethod:     method,
				UploadSource:       telemetrycontract.TrajectoryUploadSourceBrokerHarvest,
				ObjectPath:         "hub-1/trajectories/v1/raw/project=proj-1/agent=agent-1/run=run-1/antigravity/.gemini/antigravity/state.vscdb/g2-0000000000000000.seg.gz",
				CommittedAt:        "2026-11-30T06:00:00Z",
				ManifestDigest:     "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
			}
			raw, err := json.Marshal(producer)
			if err != nil {
				t.Fatalf("marshal producer manifest: %v", err)
			}
			var got SegmentManifest
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal into SegmentManifest: %v", err)
			}
			if got.ArtifactKind != telemetrycontract.TrajectoryArtifactKindSnapshot {
				t.Fatalf("ArtifactKind = %q, want snapshot", got.ArtifactKind)
			}
			if got.SnapshotMethod != method {
				t.Fatalf("SnapshotMethod = %q, want %q", got.SnapshotMethod, method)
			}
			if got.ArtifactSize == nil || *got.ArtifactSize != size {
				t.Fatalf("ArtifactSize = %v, want %d", got.ArtifactSize, size)
			}
			if got.ArtifactSHA256 != producer.ArtifactSHA256 {
				t.Fatalf("ArtifactSHA256 = %q, want %q", got.ArtifactSHA256, producer.ArtifactSHA256)
			}
		})
	}
}

func TestStampedUsageRecordFieldsMatchesStamper(t *testing.T) {
	rt := reflect.TypeOf(StampedUsageRecordFields{})
	structKeys := make(map[string]struct{}, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		tag := rt.Field(i).Tag.Get("json")
		name := strings.Split(tag, ",")[0]
		if name == "" || name == "-" {
			t.Fatalf("StampedUsageRecordFields.%s has missing json tag", rt.Field(i).Name)
		}
		structKeys[name] = struct{}{}
	}

	if len(structKeys) != len(reservedUsageRecordKeys) {
		t.Fatalf("StampedUsageRecordFields has %d keys, reservedUsageRecordKeys has %d", len(structKeys), len(reservedUsageRecordKeys))
	}
	for k := range reservedUsageRecordKeys {
		if _, ok := structKeys[k]; !ok {
			t.Errorf("reservedUsageRecordKeys contains %q missing from StampedUsageRecordFields", k)
		}
	}
	for k := range structKeys {
		if _, ok := reservedUsageRecordKeys[k]; !ok {
			t.Errorf("StampedUsageRecordFields contains %q missing from reservedUsageRecordKeys", k)
		}
	}

	billingUser := "user-1"
	agentSlug := "agent-slug-1"
	parentAgent := "parent-1"
	launchID := "launch-1"
	hcDigest := "sha256:hc"
	tplDigest := "sha256:tpl"

	stamped := map[string]any{}
	StampUsageRecordMap(stamped, RunAttribution{
		HubID:               "hub-1",
		OriginHubID:         "hub-origin-1",
		ProjectID:           "proj-1",
		BillingUserID:       &billingUser,
		AgentID:             "agent-1",
		AgentSlug:           &agentSlug,
		ParentAgentID:       &parentAgent,
		RunID:               "run-1",
		LaunchID:            &launchID,
		HarnessConfig:       "claude",
		HarnessConfigDigest: &hcDigest,
		Template:            "default",
		TemplateDigest:      &tplDigest,
		LabelsPresent:       true,
		Labels:              []LabelKV{{Key: "env", Value: "test"}},
	}, 7, "0123456789abcdef0123456789", 42, "gs://b/h/trajectories/v1/atif/x.json")

	if len(stamped) != len(structKeys) {
		t.Fatalf("StampUsageRecordMap wrote %d keys, StampedUsageRecordFields has %d", len(stamped), len(structKeys))
	}
	for k := range stamped {
		if _, ok := structKeys[k]; !ok {
			t.Errorf("StampUsageRecordMap wrote key %q missing from StampedUsageRecordFields", k)
		}
	}
	for k := range structKeys {
		if _, ok := stamped[k]; !ok {
			t.Errorf("StampedUsageRecordFields key %q not written by StampUsageRecordMap", k)
		}
	}

	// Pin value types as well as key names: marshal the stamped map and strictly
	// unmarshal into StampedUsageRecordFields with DisallowUnknownFields.
	raw, err := json.Marshal(stamped)
	if err != nil {
		t.Fatalf("marshal stamped map: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var decoded StampedUsageRecordFields
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("strict unmarshal stamped map into StampedUsageRecordFields: %v", err)
	}
	if decoded.HubID != "hub-1" || decoded.ReleaseSeq != 7 || decoded.RowOrdinal != 42 ||
		decoded.BillingUserID == nil || *decoded.BillingUserID != billingUser ||
		decoded.TrajectoryGCSURI == nil || *decoded.TrajectoryGCSURI != "gs://b/h/trajectories/v1/atif/x.json" ||
		len(decoded.Labels) != 1 || decoded.Labels[0].Key != "env" || decoded.Labels[0].Value != "test" {
		t.Fatalf("decoded StampedUsageRecordFields mismatch: %+v", decoded)
	}
}
