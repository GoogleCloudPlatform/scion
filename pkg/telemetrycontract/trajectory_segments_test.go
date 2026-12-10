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
	"strings"
	"testing"
)

func TestTrajectorySegmentPaths(t *testing.T) {
	if got, want := TrajectorySegmentsPrepareAgentPath("agent-1"), "/api/v1/agents/agent-1/trajectory/segments:prepare"; got != want {
		t.Errorf("PreparePath = %q, want %q", got, want)
	}
	if got, want := TrajectorySegmentsCommitAgentPath("agent-1"), "/api/v1/agents/agent-1/trajectory/segments:commit"; got != want {
		t.Errorf("CommitPath = %q, want %q", got, want)
	}
	if got, want := TrajectorySegmentContentAgentPath("agent-1", "seg-1"), "/api/v1/agents/agent-1/trajectory/segments/seg-1/content"; got != want {
		t.Errorf("ContentPath = %q, want %q", got, want)
	}

	obj := TrajectoryRawObjectPath("hub-1", "proj-1", "agent-1", "run-1", "claude", ".claude/projects/-workspace/abc.jsonl", 2, 4096)
	wantObj := "hub-1/trajectories/v1/raw/project=proj-1/agent=agent-1/run=run-1/claude/.claude/projects/-workspace/abc.jsonl/g2-0000000000004096.seg.gz"
	if obj != wantObj {
		t.Errorf("ObjectPath = %q, want %q", obj, wantObj)
	}
	if got, want := TrajectoryRawManifestPath(obj), wantObj+".manifest.json"; got != want {
		t.Errorf("ManifestPath = %q, want %q", got, want)
	}
}

func TestValidateTrajectoryRelativePath(t *testing.T) {
	valid := []string{
		".claude/projects/-workspace/0b6f1234.jsonl",
		".claude/projects/-workspace/sess/subagents/agent-abc.jsonl",
	}
	for _, p := range valid {
		if err := ValidateTrajectoryRelativePath("claude", p); err != nil {
			t.Errorf("expected valid path %q, got error: %v", p, err)
		}
	}

	invalid := []struct {
		name    string
		harness string
		path    string
	}{
		{"empty", "claude", ""},
		{"absolute", "claude", "/.claude/projects/a.jsonl"},
		{"trailing slash", "claude", ".claude/projects/a.jsonl/"},
		{"dotdot", "claude", ".claude/projects/../etc/passwd.jsonl"},
		{"dot", "claude", ".claude/projects/./a.jsonl"},
		{"empty element", "claude", ".claude/projects//a.jsonl"},
		{"backslash", "claude", `.claude/projects\a.jsonl`},
		{"nul byte", "claude", ".claude/projects/a\x00.jsonl"},
		{"control char", "claude", ".claude/projects/a\n.jsonl"},
		{"del char", "claude", ".claude/projects/a\x7f.jsonl"},
		{"too long", "claude", ".claude/projects/" + strings.Repeat("a", TrajectoryMaxRelativePathBytes) + ".jsonl"},
		{"wrong prefix", "claude", ".codex/sessions/a.jsonl"},
		{"wrong suffix", "claude", ".claude/projects/-workspace/a.json"},
		{"bare suffix", "claude", ".claude/projects/.jsonl"},
		{"seg.gz element", "claude", ".claude/projects/a.jsonl/g0-0000000000000000.seg.gz/x.jsonl"},
		{"manifest.json element", "claude", ".claude/projects/a.jsonl/g0-0000000000000000.seg.gz.manifest.json/x.jsonl"},
		{"wrong root for codex", "codex", ".claude/projects/-workspace/a.jsonl"},
		{"unsupported harness", "unknown-harness", ".claude/projects/-workspace/a.jsonl"},
	}
	for _, tc := range invalid {
		if err := ValidateTrajectoryRelativePath(tc.harness, tc.path); err == nil {
			t.Errorf("%s: expected error for (%q, %q), got nil", tc.name, tc.harness, tc.path)
		}
	}

	// Codex, Gemini CLI, Pi, Antigravity, and OpenCode path matching and rule kind resolution.
	ruleTests := []struct {
		harness  string
		path     string
		wantKind string
		wantErr  bool
	}{
		{"codex", ".codex/sessions/2026/11/29/rollout-2026-11-29T18-17-56-01a22887-29eb-7a42-8f7d-5c4ed483a532.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"codex", ".codex/sessions/rollout-flat.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"codex", ".codex/sessions/.jsonl", "", true},
		{"codex", ".codex/sessions/2026/11/29/rollout.json", "", true},
		{"codex", ".codex/other/rollout.jsonl", "", true},
		{"gemini-cli", ".gemini/tmp/workspace/chats/session-2026-11-29T18-18-1c1f772f.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"gemini-cli", ".gemini/tmp/proj-hash-abc/chats/session-001.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"gemini-cli", ".gemini/tmp/a/b/chats/session-001.jsonl", "", true},
		{"gemini-cli", ".gemini/tmp/workspace/chats/other.jsonl", "", true},
		{"gemini-cli", ".gemini/tmp/workspace/chats/session-001.json", "", true},
		{"gemini-cli", ".gemini/tmp/workspace/session-001.jsonl", "", true},
		{"gemini-cli", ".claude/projects/-workspace/a.jsonl", "", true},
		{"pi", ".pi/agent/sessions/--workspace--/2026-11-29T18-00-00Z_abc123.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"pi", ".pi/agent/sessions/flat-session.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"pi", ".pi/agent/sessions/--workspace--/session.json", "", true},
		{"pi", ".pi/agent/other/session.jsonl", "", true},
		{"pi", ".pi/agent/sessions/../auth.jsonl", "", true},
		{"antigravity", ".gemini/antigravity-cli/conversations/conv-1.db", TrajectoryArtifactKindSnapshot, false},
		{"antigravity", ".gemini/antigravity-cli/conversations/sub/conv-1.db", "", true},
		{"antigravity", ".gemini/antigravity-cli/brain/conv-1/.system_generated/logs/transcript_full.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"antigravity", ".gemini/antigravity-cli/brain/conv-1/other.jsonl", "", true},
		{"antigravity", ".gemini/antigravity-cli/brain/a/b/.system_generated/logs/transcript_full.jsonl", "", true},
		{"antigravity", ".gemini/antigravity-cli/conversations/conv-1.db-wal", "", true},
		{"opencode", ".local/share/opencode/opencode.db", TrajectoryArtifactKindSnapshot, false},
		{"opencode", ".local/share/opencode/opencode-dev.db", "", true},
		{"opencode", ".local/share/opencode/opencode-next.db", "", true},
		{"opencode", ".local/share/opencode/auth.json", "", true},
		{"opencode", ".local/share/opencode/other.db", "", true},
		{"opencode", ".local/share/opencode/sub/opencode.db", "", true},
		{"muse-code", ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/session.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"muse-code", ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/subagents/00000002-0000-4000-8000-000000000002/session.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"muse-code", ".local/share/muse/sessions/2026/11/29/00000001-0000-4000-8000-000000000001/observers/00000003-0000-4000-8000-000000000003/session.jsonl", TrajectoryArtifactKindJSONLAppend, false},
		{"muse-code", ".local/share/muse/plugins/installed.json", "", true},
		{"muse-code", ".local/share/muse/sessions/2026/11/29/sid/session.json", "", true},
		{"muse-code", ".local/share/muse/sessions/../etc/passwd.jsonl", "", true},
	}
	for _, tc := range ruleTests {
		rule, err := MatchTrajectoryArtifactRule(tc.harness, tc.path)
		if tc.wantErr {
			if err == nil {
				t.Errorf("MatchTrajectoryArtifactRule(%q, %q) = %+v, want error", tc.harness, tc.path, rule)
			}
			continue
		}
		if err != nil {
			t.Errorf("MatchTrajectoryArtifactRule(%q, %q) unexpected error: %v", tc.harness, tc.path, err)
			continue
		}
		if rule.Kind != tc.wantKind {
			t.Errorf("MatchTrajectoryArtifactRule(%q, %q).Kind = %q, want %q", tc.harness, tc.path, rule.Kind, tc.wantKind)
		}
	}
}

func TestTrajectoryCapturePolicyValidationAndStatusJSON(t *testing.T) {
	for _, valid := range []string{TrajectoryCapturePolicyFull, TrajectoryCapturePolicyMetadataOnly, TrajectoryCapturePolicyOff} {
		if !IsValidTrajectoryCapturePolicy(valid) {
			t.Errorf("IsValidTrajectoryCapturePolicy(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "FULL", "partial", "on", "disabled"} {
		if IsValidTrajectoryCapturePolicy(invalid) {
			t.Errorf("IsValidTrajectoryCapturePolicy(%q) = true, want false", invalid)
		}
	}

	raw, err := json.Marshal(TrajectoryCapturePolicyStatus{
		Policy:        TrajectoryCapturePolicyFull,
		EnforcedByHub: false,
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if got, want := string(raw), `{"policy":"full","enforced_by_hub":false}`; got != want {
		t.Errorf("JSON = %s, want %s", got, want)
	}
}

func TestValidateTrajectoryHarnessVersion(t *testing.T) {
	valid := []string{
		"",
		"2.1.280",
		"1.5.18-rc.1+build_42",
		"A_Z-0.9+x",
		strings.Repeat("a", TrajectoryMaxHarnessVersionBytes),
	}
	for _, v := range valid {
		if err := ValidateTrajectoryHarnessVersion(v); err != nil {
			t.Errorf("ValidateTrajectoryHarnessVersion(%q) = %v, want nil", v, err)
		}
	}

	invalid := []struct {
		name string
		val  string
	}{
		{"too long", strings.Repeat("a", TrajectoryMaxHarnessVersionBytes+1)},
		{"space", "2.1.0 (abc)"},
		{"leading space", " 2.1.0"},
		{"slash", "2.1.0/beta"},
		{"colon", "claude:2.1.0"},
		{"newline", "2.1.0\n"},
		{"nul", "2.1.0\x00"},
		{"non-ascii", "2.1.0-é"},
	}
	for _, tc := range invalid {
		if err := ValidateTrajectoryHarnessVersion(tc.val); err == nil {
			t.Errorf("%s: ValidateTrajectoryHarnessVersion(%q) = nil, want error", tc.name, tc.val)
		}
	}
}

func TestTrajectorySegmentManifest_V1AndV2Compatibility(t *testing.T) {
	if TrajectoryManifestSchemaVersion != "2" {
		t.Fatalf("TrajectoryManifestSchemaVersion = %q, want %q", TrajectoryManifestSchemaVersion, "2")
	}

	// P5-era v1 manifest has no v2 fields and must unmarshal cleanly without error.
	v1JSON := `{"schema_version":"1","hub_id":"hub-1","project_id":"proj-1","agent_id":"agent-1","run_id":"run-1","harness":"claude","harness_config":"claude-default","template":"developer","native_relative_path":".claude/projects/-workspace/s.jsonl","artifact_kind":"jsonl_append","generation":0,"byte_start":0,"byte_end":10,"raw_sha256":"` + strings.Repeat("a", 64) + `","compressed_size":20,"compressed_sha256":"` + strings.Repeat("b", 64) + `","content_encoding":"gzip","incomplete_tail":false,"object_path":"hub-1/obj.seg.gz","committed_at":"2026-11-28T00:00:00Z","manifest_digest":"` + strings.Repeat("c", 64) + `"}`
	var m1 TrajectorySegmentManifest
	if err := json.Unmarshal([]byte(v1JSON), &m1); err != nil {
		t.Fatalf("Unmarshal v1 manifest: %v", err)
	}
	if m1.SchemaVersion != TrajectoryManifestSchemaVersionV1 {
		t.Errorf("SchemaVersion = %q, want %q", m1.SchemaVersion, TrajectoryManifestSchemaVersionV1)
	}
	if m1.LaunchID != "" || m1.AgentSlug != "" || m1.ParentAgentID != "" ||
		m1.HarnessConfigDigest != "" || m1.TemplateDigest != "" ||
		len(m1.LabelsAtLaunch) != 0 || m1.HarnessVersion != "" {
		t.Errorf("expected zero v2 fields for v1 manifest, got %+v", m1)
	}
	// Re-marshaling a v1 manifest omits all empty v2 fields.
	reMarshaled, err := json.Marshal(m1)
	if err != nil {
		t.Fatalf("Marshal v1 manifest: %v", err)
	}
	for _, omitted := range []string{"launch_id", "agent_slug", "parent_agent_id", "harness_config_digest", "template_digest", "labels_at_launch", "harness_version"} {
		if strings.Contains(string(reMarshaled), `"`+omitted+`"`) {
			t.Errorf("expected %q to be omitted when empty, got %s", omitted, string(reMarshaled))
		}
	}

	// v2 manifest round-trips all additive fields alongside v1 + upload_source.
	m2 := TrajectorySegmentManifest{
		SchemaVersion:       TrajectoryManifestSchemaVersion,
		HubID:               "hub-1",
		ProjectID:           "proj-1",
		AgentID:             "agent-1",
		AgentSlug:           "worker-1",
		ParentAgentID:       "parent-1",
		RunID:               "run-1",
		LaunchID:            "launch-1",
		Harness:             "claude",
		HarnessConfig:       "claude-default",
		HarnessConfigDigest: "sha256:cfg",
		HarnessVersion:      "2.1.280",
		Template:            "developer",
		TemplateDigest:      "sha256:tmpl",
		LabelsAtLaunch:      map[string]string{"area": "tokenomics"},
		NativeRelativePath:  ".claude/projects/-workspace/s.jsonl",
		ArtifactKind:        TrajectoryArtifactKindJSONLAppend,
		ContentEncoding:     TrajectoryContentEncodingGzip,
		UploadSource:        TrajectoryUploadSourceBrokerHarvest,
		ObjectPath:          "hub-1/obj.seg.gz",
		CommittedAt:         "2026-11-28T00:00:00Z",
		ManifestDigest:      strings.Repeat("d", 64),
	}
	v2Bytes, err := json.Marshal(m2)
	if err != nil {
		t.Fatalf("Marshal v2 manifest: %v", err)
	}
	var got TrajectorySegmentManifest
	if err := json.Unmarshal(v2Bytes, &got); err != nil {
		t.Fatalf("Unmarshal v2 manifest: %v", err)
	}
	if got.SchemaVersion != "2" || got.LaunchID != "launch-1" || got.AgentSlug != "worker-1" ||
		got.ParentAgentID != "parent-1" || got.HarnessConfigDigest != "sha256:cfg" ||
		got.TemplateDigest != "sha256:tmpl" || got.HarnessVersion != "2.1.280" ||
		got.LabelsAtLaunch["area"] != "tokenomics" || got.UploadSource != TrajectoryUploadSourceBrokerHarvest {
		t.Errorf("v2 round-trip mismatch: %+v", got)
	}
}
