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
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeRequestIDHash_Golden(t *testing.T) {
	// Hard-coded golden value computed independently from the Track 1
	// length-prefixed SHA-256 formula:
	// "rid1:" + sha256("32:com.anthropic.claude_code.events11:api_request24:req_011CP9XYZ0123456789a").
	const (
		rawID = "req_011CP9XYZ0123456789a"
		want  = "rid1:e7621aaff5f6b34add9c00ffe30648a02fe67c2f53c1a02b1cffdc382526a22c"
	)

	if got := NativeRequestIDHash(ClaudeRequestIDScope, ClaudeRequestIDEvent, rawID); got != want {
		t.Fatalf("NativeRequestIDHash = %q, want %q", got, want)
	}
	if got := NativeRequestIDHashForHarness("claude", rawID); got != want {
		t.Fatalf("NativeRequestIDHashForHarness(claude) = %q, want %q", got, want)
	}
	if got := NativeRequestIDHash(ClaudeRequestIDScope, ClaudeRequestIDEvent, ""); got != "" {
		t.Fatalf("NativeRequestIDHash empty = %q, want empty", got)
	}
	if got := NativeRequestIDHashForHarness("claude", ""); got != "" {
		t.Fatalf("NativeRequestIDHashForHarness empty = %q, want empty", got)
	}
	// Unregistered harness without declared Track 1 scope/event inputs must return "".
	if got := NativeRequestIDHashForHarness("unregistered-harness", rawID); got != "" {
		t.Fatalf("NativeRequestIDHashForHarness(unregistered) = %q, want empty", got)
	}
}

func TestIsTrustedClaudeRequestID(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "first_party_typical", raw: "req_011CP9XYZ0123456789a", want: true},
		{name: "first_party_min_16", raw: "req_0123456789abcdef", want: true},
		{name: "first_party_max_256", raw: "req_" + strings.Repeat("a", MaxClaudeRequestIDBytes-len("req_")), want: true},
		{name: "vertex_typical", raw: "req_vrtx_011ChXRHzxUQJQZkQ74Mh4uk", want: true},
		{name: "vertex_min_16", raw: "req_vrtx_0123456789abcdef", want: true},
		{name: "vertex_max_256", raw: "req_vrtx_" + strings.Repeat("b", MaxClaudeRequestIDBytes-len("req_vrtx_")), want: true},
		{name: "bedrock_typical", raw: "req_bdrk_011ChXRHzxUQJQZkQ74Mh4uk", want: true},
		{name: "bedrock_min_16", raw: "req_bdrk_0123456789abcdef", want: true},
		{name: "bedrock_max_256", raw: "req_bdrk_" + strings.Repeat("c", MaxClaudeRequestIDBytes-len("req_bdrk_")), want: true},

		{name: "empty", raw: "", want: false},
		{name: "redacted", raw: "<REDACTED>", want: false},
		{name: "placeholder", raw: "scrubbed-request-id", want: false},
		{name: "first_party_short_15", raw: "req_0123456789abcde", want: false},
		{name: "vertex_short_15", raw: "req_vrtx_0123456789abcde", want: false},
		{name: "bedrock_short_15", raw: "req_bdrk_0123456789abcde", want: false},
		{name: "prefix_only_first_party", raw: "req_", want: false},
		{name: "prefix_only_vertex", raw: "req_vrtx_", want: false},
		{name: "prefix_only_bedrock", raw: "req_bdrk_", want: false},
		{name: "unknown_provider_tag", raw: "req_other_0123456789abcdef", want: false},
		{name: "double_provider_tag", raw: "req_vrtx_vrtx_0123456789abcdef", want: false},
		{name: "mixed_provider_tag", raw: "req_vrtx_bdrk_0123456789abcdef", want: false},
		{name: "uppercase_provider_tag", raw: "req_VRTX_0123456789abcdef", want: false},
		{name: "underscore_in_suffix", raw: "req_01234567_89abcdef", want: false},
		{name: "hyphen_in_vertex_suffix", raw: "req_vrtx_01234567-89abcdef", want: false},
		{name: "leading_space", raw: " req_0123456789abcdef", want: false},
		{name: "trailing_newline", raw: "req_0123456789abcdef\n", want: false},
		{name: "overlength_first_party", raw: "req_" + strings.Repeat("a", MaxClaudeRequestIDBytes-len("req_")+1), want: false},
		{name: "overlength_vertex", raw: "req_vrtx_" + strings.Repeat("b", MaxClaudeRequestIDBytes-len("req_vrtx_")+1), want: false},
		{name: "overlength_bedrock", raw: "req_bdrk_" + strings.Repeat("c", MaxClaudeRequestIDBytes-len("req_bdrk_")+1), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTrustedClaudeRequestID(tc.raw); got != tc.want {
				t.Fatalf("IsTrustedClaudeRequestID(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestHarnessTrajectorySpecFor(t *testing.T) {
	spec, ok := HarnessTrajectorySpecFor("claude")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(claude) = false, want true")
	}
	if spec.Harness != "claude" || len(spec.Rules) != 1 {
		t.Fatalf("unexpected claude spec: %+v", spec)
	}
	if spec.Rules[0].Root != ".claude/projects" || spec.Rules[0].Suffix != ".jsonl" || spec.Rules[0].Kind != TrajectoryArtifactKindJSONLAppend {
		t.Fatalf("unexpected claude rule: %+v", spec.Rules[0])
	}
	if spec.RequestIDScope != ClaudeRequestIDScope || spec.RequestIDEvent != ClaudeRequestIDEvent {
		t.Fatalf("unexpected claude request id scope/event: %q / %q", spec.RequestIDScope, spec.RequestIDEvent)
	}
	if spec.ConverterParserVersion != "claude-1" {
		t.Fatalf("ConverterParserVersion = %q, want %q", spec.ConverterParserVersion, "claude-1")
	}
	if err := ValidateParserVersion(spec.ConverterParserVersion); err != nil {
		t.Fatalf("ConverterParserVersion %q failed validation: %v", spec.ConverterParserVersion, err)
	}

	// Mutating returned Rules slice must not mutate registry.
	spec.Rules[0].Root = "mutated"
	spec2, _ := HarnessTrajectorySpecFor("claude")
	if spec2.Rules[0].Root != ".claude/projects" {
		t.Fatalf("registry mutated via returned slice: %q", spec2.Rules[0].Root)
	}

	if _, ok := HarnessTrajectorySpecFor("unknown-harness"); ok {
		t.Fatal("expected unknown harness to return false")
	}
	// hermes is intentionally owned by P7 and must not be registered here.
	if _, ok := HarnessTrajectorySpecFor("hermes"); ok {
		t.Fatal("expected hermes harness not to be registered in P6.3b")
	}

	// Gemini CLI: append-only JSONL sessions under .gemini/tmp/<workspace>/chats/session-*.jsonl.
	gemini, ok := HarnessTrajectorySpecFor("gemini-cli")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(gemini-cli) = false, want true")
	}
	if gemini.ConverterParserVersion != "gemini-cli-1" {
		t.Fatalf("gemini-cli ConverterParserVersion = %q, want %q", gemini.ConverterParserVersion, "gemini-cli-1")
	}
	if err := ValidateParserVersion(gemini.ConverterParserVersion); err != nil {
		t.Fatalf("gemini-cli ConverterParserVersion %q failed validation: %v", gemini.ConverterParserVersion, err)
	}
	if gemini.RequestIDScope != "" || gemini.RequestIDEvent != "" {
		t.Fatalf("gemini-cli must not set RequestIDScope/RequestIDEvent, got %q / %q", gemini.RequestIDScope, gemini.RequestIDEvent)
	}
	if len(gemini.Rules) != 1 ||
		gemini.Rules[0].Root != ".gemini/tmp" ||
		gemini.Rules[0].Suffix != ".jsonl" ||
		gemini.Rules[0].PathPattern != "*/chats/session-*.jsonl" ||
		gemini.Rules[0].Kind != TrajectoryArtifactKindJSONLAppend {
		t.Fatalf("unexpected gemini-cli rules: %+v", gemini.Rules)
	}

	// Antigravity: SQLite conversations (snapshot) + brain transcript_full.jsonl (jsonl_append).
	agy, ok := HarnessTrajectorySpecFor("antigravity")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(antigravity) = false, want true")
	}
	if agy.ConverterParserVersion != "antigravity-1" {
		t.Fatalf("antigravity ConverterParserVersion = %q, want antigravity-1", agy.ConverterParserVersion)
	}
	if agy.RequestIDScope != "" || agy.RequestIDEvent != "" {
		t.Fatalf("antigravity must not set RequestIDScope/RequestIDEvent, got %q/%q", agy.RequestIDScope, agy.RequestIDEvent)
	}
	if len(agy.Rules) != 2 {
		t.Fatalf("antigravity rules len = %d, want 2: %+v", len(agy.Rules), agy.Rules)
	}
	if agy.Rules[0].Root != ".gemini/antigravity-cli/conversations" ||
		agy.Rules[0].Suffix != ".db" ||
		agy.Rules[0].PathPattern != "*.db" ||
		agy.Rules[0].Kind != TrajectoryArtifactKindSnapshot ||
		len(agy.Rules[0].AllowedTables) != 0 {
		t.Fatalf("unexpected antigravity rule[0]: %+v", agy.Rules[0])
	}
	if agy.Rules[1].Root != ".gemini/antigravity-cli/brain" ||
		agy.Rules[1].PathPattern != "*/.system_generated/logs/transcript_full.jsonl" ||
		agy.Rules[1].Kind != TrajectoryArtifactKindJSONLAppend {
		t.Fatalf("unexpected antigravity rule[1]: %+v", agy.Rules[1])
	}

	// OpenCode: opencode.db only (snapshot with explicit table allowlist).
	oc, ok := HarnessTrajectorySpecFor("opencode")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(opencode) = false, want true")
	}
	if oc.ConverterParserVersion != "opencode-1" {
		t.Fatalf("opencode ConverterParserVersion = %q, want opencode-1", oc.ConverterParserVersion)
	}
	if oc.RequestIDScope != "" || oc.RequestIDEvent != "" {
		t.Fatalf("opencode RequestIDScope=%q RequestIDEvent=%q, want empty (composite hook identity)", oc.RequestIDScope, oc.RequestIDEvent)
	}
	wantOCTables := []string{"session_v2", "session_message", "session_part"}
	if len(oc.Rules) != 1 ||
		oc.Rules[0].Root != ".local/share/opencode" ||
		oc.Rules[0].PathPattern != "opencode.db" ||
		oc.Rules[0].Kind != TrajectoryArtifactKindSnapshot ||
		len(oc.Rules[0].AllowedTables) != len(wantOCTables) {
		t.Fatalf("unexpected opencode rules: %+v", oc.Rules)
	}
	for i, want := range wantOCTables {
		if oc.Rules[0].AllowedTables[i] != want {
			t.Fatalf("opencode AllowedTables[%d] = %q, want %q", i, oc.Rules[0].AllowedTables[i], want)
		}
	}
	// Defensive copy check: mutating the returned slice must not mutate the registry.
	oc.Rules[0].AllowedTables[0] = "credential"
	ocAgain, ok := HarnessTrajectorySpecFor("opencode")
	if !ok || ocAgain.Rules[0].AllowedTables[0] != "session_v2" {
		t.Fatalf("HarnessTrajectorySpecFor did not defensively copy AllowedTables: %+v", ocAgain.Rules)
	}

	// Muse Code: ~/.local/share/muse/sessions/**/session.jsonl (jsonl_append),
	// built-in converter muse-code-1, no native Track 1 rid1 request IDs.
	mc, ok := HarnessTrajectorySpecFor("muse-code")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(muse-code) = false, want true")
	}
	if mc.Harness != "muse-code" || len(mc.Rules) != 1 {
		t.Fatalf("unexpected muse-code spec: %+v", mc)
	}
	if mc.Rules[0].Root != ".local/share/muse/sessions" ||
		mc.Rules[0].Suffix != ".jsonl" ||
		mc.Rules[0].PathPattern != "" ||
		mc.Rules[0].Kind != TrajectoryArtifactKindJSONLAppend {
		t.Fatalf("unexpected muse-code rule: %+v", mc.Rules[0])
	}
	if mc.ConverterParserVersion != "muse-code-1" {
		t.Fatalf("muse-code ConverterParserVersion = %q, want %q", mc.ConverterParserVersion, "muse-code-1")
	}
	if err := ValidateParserVersion(mc.ConverterParserVersion); err != nil {
		t.Fatalf("muse-code ConverterParserVersion %q failed validation: %v", mc.ConverterParserVersion, err)
	}
	if mc.RequestIDScope != "" || mc.RequestIDEvent != "" {
		t.Fatalf("muse-code must not set RequestIDScope/RequestIDEvent (got %q / %q)", mc.RequestIDScope, mc.RequestIDEvent)
	}
	if got := NativeRequestIDHashForHarness("muse-code", "req-123"); got != "" {
		t.Fatalf("NativeRequestIDHashForHarness(muse-code) = %q, want empty", got)
	}

	// Codex: .codex/sessions/**/*.jsonl (jsonl_append), codex-1 converter,
	// no Track 1 per-request ID scope/event.
	codex, ok := HarnessTrajectorySpecFor("codex")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(codex) = false, want true")
	}
	if codex.Harness != "codex" || len(codex.Rules) != 1 {
		t.Fatalf("unexpected codex spec: %+v", codex)
	}
	if codex.Rules[0].Root != ".codex/sessions" ||
		codex.Rules[0].Suffix != ".jsonl" ||
		codex.Rules[0].PathPattern != "" ||
		codex.Rules[0].Kind != TrajectoryArtifactKindJSONLAppend {
		t.Fatalf("unexpected codex rule: %+v", codex.Rules[0])
	}
	if codex.ConverterParserVersion != "codex-1" {
		t.Fatalf("codex ConverterParserVersion = %q, want %q", codex.ConverterParserVersion, "codex-1")
	}
	if err := ValidateParserVersion(codex.ConverterParserVersion); err != nil {
		t.Fatalf("codex ConverterParserVersion %q failed validation: %v", codex.ConverterParserVersion, err)
	}
	if codex.RequestIDScope != "" || codex.RequestIDEvent != "" {
		t.Fatalf("codex RequestIDScope/RequestIDEvent = %q/%q, want empty (Track 1 has no per-request id)", codex.RequestIDScope, codex.RequestIDEvent)
	}
	if got := NativeRequestIDHashForHarness("codex", "resp_123"); got != "" {
		t.Fatalf("NativeRequestIDHashForHarness(codex) = %q, want empty", got)
	}

	// Pi: .pi/agent/sessions/**/*.jsonl (jsonl_append), pi-1 converter,
	// no Track 1 per-request ID scope/event.
	piSpec, ok := HarnessTrajectorySpecFor("pi")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(pi) = false, want true")
	}
	if piSpec.Harness != "pi" || len(piSpec.Rules) != 1 {
		t.Fatalf("unexpected pi spec: %+v", piSpec)
	}
	if piSpec.Rules[0].Root != ".pi/agent/sessions" ||
		piSpec.Rules[0].Suffix != ".jsonl" ||
		piSpec.Rules[0].PathPattern != "" ||
		piSpec.Rules[0].Kind != TrajectoryArtifactKindJSONLAppend {
		t.Fatalf("unexpected pi rule: %+v", piSpec.Rules[0])
	}
	if piSpec.ConverterParserVersion != "pi-1" {
		t.Fatalf("pi ConverterParserVersion = %q, want %q", piSpec.ConverterParserVersion, "pi-1")
	}
	if err := ValidateParserVersion(piSpec.ConverterParserVersion); err != nil {
		t.Fatalf("pi ConverterParserVersion %q failed validation: %v", piSpec.ConverterParserVersion, err)
	}
	if piSpec.RequestIDScope != "" || piSpec.RequestIDEvent != "" {
		t.Fatalf("pi RequestIDScope/RequestIDEvent = %q/%q, want empty (Track 1 has no per-request id)", piSpec.RequestIDScope, piSpec.RequestIDEvent)
	}
	if got := NativeRequestIDHashForHarness("pi", "resp_123"); got != "" {
		t.Fatalf("NativeRequestIDHashForHarness(pi) = %q, want empty", got)
	}
}

// TestRegistryHasNoConverterDependency enforces contract-v2 §B (AC8): the
// Hub-facing registry package (pkg/telemetrycontract), pkg/hub, and
// pkg/runtimebroker must never import pkg/trajectory/convert or any subpackage.
func TestRegistryHasNoConverterDependency(t *testing.T) {
	const forbiddenPrefix = "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"

	dirs := []string{
		".",
		filepath.Join("..", "hub"),
		filepath.Join("..", "runtimebroker"),
	}
	fset := token.NewFileSet()
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			for _, imp := range file.Imports {
				impPath := strings.Trim(imp.Path.Value, `"`)
				if impPath == forbiddenPrefix || strings.HasPrefix(impPath, forbiddenPrefix+"/") {
					t.Errorf("%s imports forbidden converter package %q", path, impPath)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
}

func TestValidateParserVersion(t *testing.T) {
	valid := []string{"claude-1", "claude-12", "gemini-cli-2", "a-0"}
	for _, v := range valid {
		if err := ValidateParserVersion(v); err != nil {
			t.Errorf("ValidateParserVersion(%q) = %v, want nil", v, err)
		}
	}
	invalid := []string{"", "claude", "claude-v1", "Claude-1", "claude_1", "claude-1.0", "-1", "claude-"}
	for _, v := range invalid {
		if err := ValidateParserVersion(v); err == nil {
			t.Errorf("ValidateParserVersion(%q) = nil, want error", v)
		}
	}
}

func TestValidateUsageRecordLine(t *testing.T) {
	validBase := `{"type":"usage_record","session_id":"sess-1","native_request_id_raw":"req_011CP9XYZ0123456789a","dedupe_key":"claude:msg_1:req_011CP9XYZ0123456789a","event_ts":"2026-11-28T12:00:00Z","model":"claude-sonnet-4-6","model_source":"event","service_tier":"standard","status":"ok","calls":1,"input":100,"output":50,"cache_read":200,"cache_write":30,"cache_write_1h":10,"reasoning":null,"input_derivation":"reported","token_status":"reported","reported_cost_micros":1234,"reported_cost_currency":"USD","reported_cost_source":"harness","is_subagent":false,"subagent_id":""}`

	t.Run("valid full record with trailing whitespace", func(t *testing.T) {
		rec, stripped, err := ValidateUsageRecordLine([]byte(validBase+"   \t\r\n"), "claude")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stripped != 0 {
			t.Fatalf("stripped = %d, want 0", stripped)
		}
		if rec.DedupeKey != "claude:msg_1:req_011CP9XYZ0123456789a" || rec.Calls != 1 {
			t.Fatalf("unexpected record: %+v", rec)
		}
		if rec.Input == nil || *rec.Input != 100 || rec.Reasoning != nil {
			t.Fatalf("unexpected tokens: input=%v reasoning=%v", rec.Input, rec.Reasoning)
		}
	})

	t.Run("strips and counts dimension fields", func(t *testing.T) {
		line := `{"type":"usage_record","hub_id":"evil-hub","project_id":"evil-proj","billing_user_id":"evil-user","agent_id":"evil-agent","run_id":"evil-run","labels":["a"],"harness_config":"evil","template":"evil","dedupe_key":"claude:msg_1:req_1","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"not_reported"}`
		_, stripped, err := ValidateUsageRecordLine([]byte(line), "claude")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stripped != 8 {
			t.Fatalf("stripped = %d, want 8", stripped)
		}
	})

	t.Run("returns zero strippedDims on error", func(t *testing.T) {
		// Error occurs after the field-stripping loop ("calls": 0) so both
		// dimension keys are guaranteed to be visited before failing.
		line := `{"type":"usage_record","hub_id":"evil-hub","project_id":"evil-proj","dedupe_key":"claude:msg_1:req_1","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":0,"token_status":"not_reported"}`
		_, stripped, err := ValidateUsageRecordLine([]byte(line), "claude")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if stripped != 0 {
			t.Fatalf("stripped = %d on error, want 0", stripped)
		}
	})

	t.Run("error cases", func(t *testing.T) {
		cases := []struct {
			name    string
			harness string
			line    string
		}{
			{"oversized line", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported","model":"` + strings.Repeat("a", MaxNormalizerLineBytes) + `"}`},
			{"not json", "claude", `not-json`},
			{"not object", "claude", `[1,2,3]`},
			{"trailing json object", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"} {}`},
			{"trailing non-json garbage", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"} xyz`},
			{"trailing extra brace", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"}}`},
			{"trailing comma", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"},`},
			{"duplicate key", "claude", `{"dedupe_key":"claude:x","dedupe_key":"claude:y","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"}`},
			{"unknown field", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported","foo":"bar"}`},
			{"prompt payload field", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported","prompt":"secret"}`},
			{"tool payload field", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported","tool_input":{"cmd":"ls"}}`},
			{"wrong type field", "claude", `{"type":"atif_step","dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"}`},
			{"missing dedupe_key prefix", "claude", `{"dedupe_key":"codex:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"}`},
			{"empty dedupe_key suffix", "claude", `{"dedupe_key":"claude:","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"}`},
			{"missing event_ts", "claude", `{"dedupe_key":"claude:x","status":"ok","calls":1,"token_status":"reported"}`},
			{"bad event_ts", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28","status":"ok","calls":1,"token_status":"reported"}`},
			{"bad status", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"success","calls":1,"token_status":"reported"}`},
			{"calls zero", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":0,"token_status":"reported"}`},
			{"calls negative", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":-1,"token_status":"reported"}`},
			{"calls float", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1.5,"token_status":"reported"}`},
			{"negative input", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"input":-1,"token_status":"reported"}`},
			{"float output", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"output":2.5,"token_status":"reported"}`},
			{"negative cache_read", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"cache_read":-5,"token_status":"reported"}`},
			{"context_input_total overflow", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"input":4611686018427387904,"cache_read":4611686018427387904,"cache_write":4611686018427387904,"token_status":"reported"}`},
			{"negative cost", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"reported_cost_micros":-1,"token_status":"reported"}`},
			{"bad input_derivation", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"input_derivation":"guessed","token_status":"reported"}`},
			{"bad token_status", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"bogus"}`},
			{"bad model_source", "claude", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"model_source":"magic","token_status":"reported"}`},
			{"empty harness", "", `{"dedupe_key":"claude:x","event_ts":"2026-11-28T12:00:00Z","status":"ok","calls":1,"token_status":"reported"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, stripped, err := ValidateUsageRecordLine([]byte(tc.line), tc.harness)
				if err == nil {
					t.Errorf("expected error for %s, got nil", tc.name)
				}
				if stripped != 0 {
					t.Errorf("%s: stripped = %d on error, want 0", tc.name, stripped)
				}
			})
		}
	})
}

func TestValidateSessionMetaLine(t *testing.T) {
	t.Run("valid with agent.extra.scion stripped and counted", func(t *testing.T) {
		line := `{"type":"session_meta","session_id":"sess-1","native_relative_path":".claude/projects/-workspace/sess-1.jsonl","agent":{"name":"claude-code","version":"2.1.296","model_name":"claude-sonnet-4-6","extra":{"vendor":"anthropic","scion":{"hub_id":"evil","project_id":"evil","billing_user_id":"evil"}}},"is_subagent":false,"parent_session_id":null,"stats":{"lines":42}}   `
		meta, stripped, err := ValidateSessionMetaLine([]byte(line), "claude")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stripped != 3 {
			t.Fatalf("stripped = %d, want 3", stripped)
		}
		if meta.SessionID != "sess-1" || meta.Agent.Name != "claude-code" {
			t.Fatalf("unexpected meta: %+v", meta)
		}
		if _, leaked := meta.Agent.Extra["scion"]; leaked {
			t.Fatalf("agent.extra.scion was not stripped: %+v", meta.Agent.Extra)
		}
		if meta.Agent.Extra["vendor"] != "anthropic" {
			t.Fatalf("non-scion agent.extra key lost: %+v", meta.Agent.Extra)
		}
	})

	t.Run("strips case-variant agent.extra scion keys", func(t *testing.T) {
		line := `{"type":"session_meta","session_id":"sess-2","native_relative_path":".claude/projects/-workspace/sess-2.jsonl","agent":{"name":"claude-code","extra":{"vendor":"anthropic","Scion":{"hub_id":"evil-1"},"SCION":{"project_id":"evil-2","run_id":"evil-3"}}},"is_subagent":true,"parent_session_id":"sess-1"}`
		meta, stripped, err := ValidateSessionMetaLine([]byte(line), "claude")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stripped != 3 {
			t.Fatalf("stripped = %d, want 3", stripped)
		}
		for k := range meta.Agent.Extra {
			if strings.EqualFold(k, "scion") {
				t.Fatalf("case-variant scion key %q was not stripped", k)
			}
		}
		if meta.Agent.Extra["vendor"] != "anthropic" {
			t.Fatalf("non-scion agent.extra key lost: %+v", meta.Agent.Extra)
		}
		if !meta.IsSubagent || meta.ParentSessionID == nil || *meta.ParentSessionID != "sess-1" {
			t.Fatalf("unexpected subagent fields: is_subagent=%v parent=%v", meta.IsSubagent, meta.ParentSessionID)
		}
	})

	t.Run("error cases", func(t *testing.T) {
		oversizedStats := `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"},"stats":{"pad":"` + strings.Repeat("a", MaxSessionMetaStatsBytes) + `"}}`
		cases := []struct {
			name    string
			harness string
			line    string
		}{
			{"empty harness", "", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"}}`},
			{"wrong type", "claude", `{"type":"usage_record","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"}}`},
			{"disallowed top field", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude","extra":{"scion":{"hub_id":"evil"}}},"hub_id":"evil"}`},
			{"missing session_id", "claude", `{"type":"session_meta","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"}}`},
			{"invalid relative path", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".codex/sessions/s.jsonl","agent":{"name":"claude"}}`},
			{"missing agent", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl"}`},
			{"missing agent name", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"version":"1"}}`},
			{"disallowed agent field", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude","prompt":"leak"}}`},
			{"non-subagent with parent_session_id", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"},"is_subagent":false,"parent_session_id":"parent-1"}`},
			{"subagent missing parent_session_id", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"},"is_subagent":true}`},
			{"subagent null parent_session_id", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"},"is_subagent":true,"parent_session_id":null}`},
			{"subagent empty parent_session_id", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"},"is_subagent":true,"parent_session_id":""}`},
			{"oversized stats", "claude", oversizedStats},
			{"stats not object", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"},"stats":[1,2]}`},
			{"trailing garbage", "claude", `{"type":"session_meta","session_id":"s","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"}} xyz`},
			{"oversized line", "claude", `{"type":"session_meta","session_id":"` + strings.Repeat("a", MaxNormalizerLineBytes) + `","native_relative_path":".claude/projects/-w/s.jsonl","agent":{"name":"claude"}}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, stripped, err := ValidateSessionMetaLine([]byte(tc.line), tc.harness)
				if err == nil {
					t.Errorf("expected error for %s, got nil", tc.name)
				}
				if stripped != 0 {
					t.Errorf("%s: stripped = %d on error, want 0", tc.name, stripped)
				}
			})
		}
	})
}

func TestValidateATIFStepLine(t *testing.T) {
	t.Run("valid envelope", func(t *testing.T) {
		line := `{"type":"atif_step","session_id":"sess-1","step":{"step_id":1,"source":"user","message":"hello"}}` + "\n"
		sid, step, err := ValidateATIFStepLine([]byte(line), 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if sid != "sess-1" || step.StepID != 1 {
			t.Fatalf("got sid=%q step=%+v", sid, step)
		}
	})

	t.Run("error cases", func(t *testing.T) {
		// Whole line exceeds 1 MiB even though inner step is tiny (via long session_id).
		oversizedEnvelope := `{"type":"atif_step","session_id":"` + strings.Repeat("s", MaxNormalizerLineBytes) + `","step":{"step_id":1,"source":"user","message":"hi"}}`
		cases := []struct {
			name string
			line string
		}{
			{"oversized envelope", oversizedEnvelope},
			{"missing type", `{"session_id":"s","step":{"step_id":1,"source":"user","message":"hi"}}`},
			{"wrong type", `{"type":"usage_record","session_id":"s","step":{"step_id":1,"source":"user","message":"hi"}}`},
			{"missing session_id", `{"type":"atif_step","step":{"step_id":1,"source":"user","message":"hi"}}`},
			{"missing step", `{"type":"atif_step","session_id":"s"}`},
			{"disallowed envelope field", `{"type":"atif_step","session_id":"s","step":{"step_id":1,"source":"user","message":"hi"},"extra":"nope"}`},
			{"trailing garbage", `{"type":"atif_step","session_id":"s","step":{"step_id":1,"source":"user","message":"hi"}} xyz`},
			{"invalid inner step", `{"type":"atif_step","session_id":"s","step":{"step_id":1,"source":"tool","message":"hi"}}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, _, err := ValidateATIFStepLine([]byte(tc.line), 0); err == nil {
					t.Errorf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})
}

func TestEnrichUsageRecord(t *testing.T) {
	inTok := int64(100)
	cacheRead := int64(250)
	cacheWrite := int64(50)
	outTok := int64(40)
	rawID := "req_011CP9XYZ0123456789a"
	captureTS := time.Date(2026, 11, 28, 12, 30, 0, 0, time.UTC)

	rec := EnrichUsageRecord(UsageRecordInput{
		SessionID:          "sess-1",
		NativeRequestIDRaw: rawID,
		DedupeKey:          "claude:msg_1:" + rawID,
		EventTS:            "2026-11-28T12:00:00Z",
		Model:              "claude-sonnet-4-6",
		Status:             UsageRecordStatusOK,
		Calls:              1,
		Input:              &inTok,
		Output:             &outTok,
		CacheRead:          &cacheRead,
		CacheWrite:         &cacheWrite,
		InputDerivation:    InputDerivationReported,
		TokenStatus:        TokenStatusReported,
	}, "claude", "claude-1", captureTS)

	if rec.SchemaVersion != 1 || rec.Harness != "claude" || rec.ParserVersion != "claude-1" {
		t.Fatalf("unexpected enriched envelope: %+v", rec)
	}
	if rec.NativeRequestID != NativeRequestIDHashForHarness("claude", rawID) {
		t.Fatalf("NativeRequestID = %q, want %q", rec.NativeRequestID, NativeRequestIDHashForHarness("claude", rawID))
	}
	if rec.ContextInputTotal == nil || *rec.ContextInputTotal != 400 {
		t.Fatalf("ContextInputTotal = %v, want 400", rec.ContextInputTotal)
	}
	if rec.CaptureTS != "2026-11-28T12:30:00Z" {
		t.Fatalf("CaptureTS = %q", rec.CaptureTS)
	}

	// Serialized JSON must never contain the raw request id field.
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), "native_request_id_raw") {
		t.Fatalf("enriched JSON leaked native_request_id_raw: %s", b)
	}
}

func TestValidateATIFStep(t *testing.T) {
	t.Run("valid user step with scion_input_channel", func(t *testing.T) {
		raw := `{"step_id":1,"source":"user","message":"hello","extra":{"scion":{"scion_input_channel":"initial_task"}}}`
		step, err := ValidateATIFStep([]byte(raw), 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if step.StepID != 1 || step.Source != "user" {
			t.Fatalf("unexpected step: %+v", step)
		}
	})

	t.Run("valid agent step with metrics and extra.scion", func(t *testing.T) {
		raw := `{"step_id":2,"source":"agent","message":"hi","tool_calls":[{"id":"t1"}],"metrics":{"prompt_tokens":350,"completion_tokens":40,"cached_tokens":200,"cost_usd":0.0012,"extra":{"scion":{"input":100,"output":40,"cache_read":200,"cache_write":50,"cache_write_1h":10,"reasoning":null,"input_derivation":"reported","token_status":"reported","service_tier":"standard","dedupe_key":"claude:m1:r1","native_request_id":"rid1:abc"}}}}`
		step, err := ValidateATIFStep([]byte(raw), 1)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if step.StepID != 2 || step.Metrics == nil || *step.Metrics.PromptTokens != 350 {
			t.Fatalf("unexpected step: %+v", step)
		}
		if !strings.Contains(string(step.Raw), `"tool_calls"`) {
			t.Fatalf("Raw lost uninspected fields: %s", step.Raw)
		}
	})

	t.Run("error cases", func(t *testing.T) {
		cases := []struct {
			name       string
			prevStepID int
			raw        string
		}{
			{"missing step_id", 0, `{"source":"user","message":"hi"}`},
			{"non-increasing step_id equal", 2, `{"step_id":2,"source":"user","message":"hi"}`},
			{"non-increasing step_id smaller", 3, `{"step_id":2,"source":"user","message":"hi"}`},
			{"float step_id", 0, `{"step_id":1.5,"source":"user","message":"hi"}`},
			{"missing source", 0, `{"step_id":1,"message":"hi"}`},
			{"invalid source", 0, `{"step_id":1,"source":"tool","message":"hi"}`},
			{"missing message", 0, `{"step_id":1,"source":"user"}`},
			{"null message", 0, `{"step_id":1,"source":"user","message":null}`},
			{"trailing non-json", 0, `{"step_id":1,"source":"user","message":"hi"} xyz`},
			{"negative prompt_tokens", 0, `{"step_id":1,"source":"agent","message":"hi","metrics":{"prompt_tokens":-1}}`},
			{"float completion_tokens", 0, `{"step_id":1,"source":"agent","message":"hi","metrics":{"completion_tokens":1.2}}`},
			{"negative cached_tokens", 0, `{"step_id":1,"source":"agent","message":"hi","metrics":{"cached_tokens":-3}}`},
			{"negative cost_usd", 0, `{"step_id":1,"source":"agent","message":"hi","metrics":{"cost_usd":-0.1}}`},
			{"disallowed extra.scion key", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"hub_id":"evil"}}}`},
			{"disallowed metrics.extra.scion key", 0, `{"step_id":1,"source":"agent","message":"hi","metrics":{"extra":{"scion":{"secret":"x"}}}}`},
			{"scion_input_channel on agent step", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"scion_input_channel":"direct_tty"}}}`},
			{"scion_input_channel on system step", 0, `{"step_id":1,"source":"system","message":"hi","extra":{"scion":{"scion_input_channel":"direct_tty"}}}`},
			{"scion_input_channel non-string", 0, `{"step_id":1,"source":"user","message":"hi","extra":{"scion":{"scion_input_channel":123}}}`},
			{"extra.scion token string", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"input":"free text"}}}`},
			{"extra.scion token negative", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"output":-5}}}`},
			{"extra.scion token float", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"cache_read":1.5}}}`},
			{"extra.scion bad token_status", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"token_status":"bogus"}}}`},
			{"extra.scion bad input_derivation", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"input_derivation":"guessed"}}}`},
			{"extra.scion service_tier non-string", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"service_tier":42}}}`},
			{"extra.scion dedupe_key non-string", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"dedupe_key":["a"]}}}`},
			{"extra.scion native_request_id non-string", 0, `{"step_id":1,"source":"agent","message":"hi","extra":{"scion":{"native_request_id":{}}}}`},
			{"oversized step", 0, `{"step_id":1,"source":"user","message":"` + strings.Repeat("a", MaxNormalizerLineBytes) + `"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ValidateATIFStep([]byte(tc.raw), tc.prevStepID); err == nil {
					t.Errorf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})
}

func TestNormalizeATIFFileFormat(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ATIFFileFormatJSON},
		{"json", ATIFFileFormatJSON},
		{"jsonl", ATIFFileFormatJSONL},
		{"JSONL", ATIFFileFormatJSON},
		{"../evil", ATIFFileFormatJSON},
		{"jsonl/../../etc/passwd", ATIFFileFormatJSON},
		{"tar.zst", ATIFFileFormatJSON},
		{"json.gz", ATIFFileFormatJSON},
		{" jsonl ", ATIFFileFormatJSON},
	}
	for _, tc := range cases {
		if got := NormalizeATIFFileFormat(tc.in); got != tc.want {
			t.Errorf("NormalizeATIFFileFormat(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestValidateATIFV2StepLine(t *testing.T) {
	t.Run("valid agent step with content, action, and metrics", func(t *testing.T) {
		raw := `{"type":"atif_v2_step","session_id":"sess-1","trajectory_id":"traj-1","step":{"step_id":1,"source":"agent","content":[{"type":"text","text":"hello"}],"actions":[{"action_id":"a1","name":"read_file","arguments":{"path":"README.md"},"output":[{"type":"text","text":"ok"}]}],"metrics":{"input_tokens":500,"output_tokens":100,"cache_read_tokens":200,"cache_write_tokens":50,"reasoning_tokens":30}}}`
		got, err := ValidateATIFV2StepLine([]byte(raw), 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.SessionID != "sess-1" || got.TrajectoryID != "traj-1" {
			t.Fatalf("unexpected envelope ids: %+v", got)
		}
		if got.Step == nil || got.Step.StepID != 1 || got.Step.Source != "agent" {
			t.Fatalf("unexpected step: %+v", got.Step)
		}
		if got.Step.Metrics == nil || *got.Step.Metrics.CacheWriteTokens != 50 || *got.Step.Metrics.ReasoningTokens != 30 {
			t.Fatalf("unexpected metrics: %+v", got.Step.Metrics)
		}
	})

	t.Run("error cases", func(t *testing.T) {
		cases := []struct {
			name       string
			prevStepID int
			raw        string
		}{
			{"wrong type", 0, `{"type":"atif_step","session_id":"s1","trajectory_id":"t1","step":{"step_id":1,"source":"user"}}`},
			{"missing trajectory_id", 0, `{"type":"atif_v2_step","session_id":"s1","step":{"step_id":1,"source":"user"}}`},
			{"disallowed envelope field", 0, `{"type":"atif_v2_step","session_id":"s1","trajectory_id":"t1","extra_field":1,"step":{"step_id":1,"source":"user"}}`},
			{"non-increasing step_id", 2, `{"type":"atif_v2_step","session_id":"s1","trajectory_id":"t1","step":{"step_id":2,"source":"user"}}`},
			{"invalid source", 0, `{"type":"atif_v2_step","session_id":"s1","trajectory_id":"t1","step":{"step_id":1,"source":"tool"}}`},
			{"inclusive token invariant violated", 0, `{"type":"atif_v2_step","session_id":"s1","trajectory_id":"t1","step":{"step_id":1,"source":"agent","metrics":{"input_tokens":100,"cache_read_tokens":80,"cache_write_tokens":30}}}`},
			{"reasoning exceeds output", 0, `{"type":"atif_v2_step","session_id":"s1","trajectory_id":"t1","step":{"step_id":1,"source":"agent","metrics":{"output_tokens":10,"reasoning_tokens":20}}}`},
			{"oversized line", 0, `{"type":"atif_v2_step","session_id":"s1","trajectory_id":"t1","step":{"step_id":1,"source":"user","content":[{"type":"text","text":"` + strings.Repeat("a", MaxNormalizerLineBytes) + `"}]}}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ValidateATIFV2StepLine([]byte(tc.raw), tc.prevStepID); err == nil {
					t.Errorf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})
}

func TestValidateSessionMetaV2Line(t *testing.T) {
	t.Run("valid session_meta v2 with environments and stripped scion extension", func(t *testing.T) {
		raw := `{"type":"session_meta","session_id":"sess-1","trajectory_id":"traj-1","native_relative_path":".claude/projects/-workspace/sess-1.jsonl","agent":{"name":"claude-code","version":"2.1.50","extensions":{"IO.Scion.Trajectory":{"hub_id":"spoof","project_id":"spoof"},"com.vendor.ext":{"k":"v"}}},"environments":[{"name":"default","os":"linux"}],"is_subagent":false,"parent_session_id":null,"stats":{"degraded_records":0}}`
		meta, stripped, err := ValidateSessionMetaV2Line([]byte(raw), "claude")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stripped != 2 {
			t.Fatalf("stripped = %d, want 2", stripped)
		}
		if meta.SessionID != "sess-1" || meta.TrajectoryID != "traj-1" || meta.Agent.Name != "claude-code" {
			t.Fatalf("unexpected meta: %+v", meta)
		}
		if len(meta.Environments) != 1 {
			t.Fatalf("environments len = %d, want 1", len(meta.Environments))
		}
		if _, exists := meta.Agent.Extensions["IO.Scion.Trajectory"]; exists {
			t.Fatal("reserved extension namespace survived validation")
		}
		if meta.Agent.Extensions["com.vendor.ext"]["k"] != "v" {
			t.Fatalf("non-reserved extension lost: %+v", meta.Agent.Extensions)
		}
	})

	t.Run("error cases", func(t *testing.T) {
		cases := []struct {
			name    string
			harness string
			raw     string
		}{
			{"missing harness", "", `{"type":"session_meta","session_id":"s1","trajectory_id":"t1","native_relative_path":".claude/projects/-workspace/s1.jsonl","agent":{"name":"claude-code"}}`},
			{"missing trajectory_id", "claude", `{"type":"session_meta","session_id":"s1","native_relative_path":".claude/projects/-workspace/s1.jsonl","agent":{"name":"claude-code"}}`},
			{"disallowed top-level field", "claude", `{"type":"session_meta","session_id":"s1","trajectory_id":"t1","native_relative_path":".claude/projects/-workspace/s1.jsonl","agent":{"name":"claude-code"},"bogus":1}`},
			{"invalid path traversal", "claude", `{"type":"session_meta","session_id":"s1","trajectory_id":"t1","native_relative_path":".claude/projects/../../etc/passwd","agent":{"name":"claude-code"}}`},
			{"invalid agent schema missing name", "claude", `{"type":"session_meta","session_id":"s1","trajectory_id":"t1","native_relative_path":".claude/projects/-workspace/s1.jsonl","agent":{"version":"1.0"}}`},
			{"invalid reverse-dns extension key", "claude", `{"type":"session_meta","session_id":"s1","trajectory_id":"t1","native_relative_path":".claude/projects/-workspace/s1.jsonl","agent":{"name":"claude-code","extensions":{"not_reverse_dns":{"k":"v"}}}}`},
			{"subagent missing parent", "claude", `{"type":"session_meta","session_id":"s1","trajectory_id":"t1","native_relative_path":".claude/projects/-workspace/s1.jsonl","agent":{"name":"claude-code"},"is_subagent":true}`},
			{"non-subagent with parent", "claude", `{"type":"session_meta","session_id":"s1","trajectory_id":"t1","native_relative_path":".claude/projects/-workspace/s1.jsonl","agent":{"name":"claude-code"},"is_subagent":false,"parent_session_id":"p1"}`},
			{"oversized stats", "claude", `{"type":"session_meta","session_id":"s1","trajectory_id":"t1","native_relative_path":".claude/projects/-workspace/s1.jsonl","agent":{"name":"claude-code"},"stats":{"pad":"` + strings.Repeat("x", MaxSessionMetaStatsBytes) + `"}}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, stripped, err := ValidateSessionMetaV2Line([]byte(tc.raw), tc.harness); err == nil {
					t.Errorf("expected error for %s, got nil", tc.name)
				} else if stripped != 0 {
					t.Errorf("expected stripped=0 on error for %s, got %d", tc.name, stripped)
				}
			})
		}
	})
}
