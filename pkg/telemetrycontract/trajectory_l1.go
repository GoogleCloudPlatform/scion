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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
)

// Track 2 L1 normalization constants and limits (P7 contract).
const (
	// TrajectoryL1UsageSchemaVersion is the schema_version stamped onto
	// enriched L1 usage_records rows.
	TrajectoryL1UsageSchemaVersion = 1

	// TrajectoryL1InventorySchemaVersion is the schema_version stamped onto
	// L1 run_inventory JSON documents.
	TrajectoryL1InventorySchemaVersion = 1

	// ATIFSchemaVersionV18 is the Harbor ATIF schema version targeted by P7.1.
	ATIFSchemaVersionV18 = "ATIF-v1.8"

	// ATIFSchemaVersionV20 is the Harbor ATIF v2.0 schema version.
	ATIFSchemaVersionV20 = "ATIF-v2.0"

	// ATIFFileFormatJSON is the file_format value for ATIF-v1.8 JSON objects.
	ATIFFileFormatJSON = "json"

	// ATIFFileFormatJSONL is the file_format value for ATIF-v2.0 consolidated
	// trajectories NDJSON objects.
	ATIFFileFormatJSONL = "jsonl"

	// MaxNormalizerLineBytes caps the maximum byte length of a single JSONL
	// output line emitted by a converter process (1 MiB).
	MaxNormalizerLineBytes = 1 << 20

	// MaxSessionMetaStatsBytes caps the serialized byte size of the optional
	// stats object on a session_meta line (64 KiB).
	MaxSessionMetaStatsBytes = 64 << 10

	// UsageRecordStatusOK and UsageRecordStatusError are the allowed status
	// values on Track 2 L1 usage_records.
	UsageRecordStatusOK    = "ok"
	UsageRecordStatusError = "error"

	// NormalizeStatusOK, NormalizeStatusNormalized, and NormalizeStatusParseFailed
	// record normalization outcomes on sessions and L0 segments.
	NormalizeStatusOK          = "ok"
	NormalizeStatusNormalized  = "normalized"
	NormalizeStatusParseFailed = "parse_failed"

	// ClaudeRequestIDScope and ClaudeRequestIDEvent are the Track 1 scope and
	// event name inputs for Claude native_request_id hashing (contract D3).
	ClaudeRequestIDScope = "com.anthropic.claude_code.events"
	ClaudeRequestIDEvent = "api_request"

	// MaxClaudeRequestIDBytes caps the accepted byte length of a trusted
	// Claude request ID across Track 1 and Track 2.
	MaxClaudeRequestIDBytes = 256
)

var (
	parserVersionPattern = regexp.MustCompile(`^[a-z0-9-]+-[0-9]+$`)

	// claudeRequestIDPattern matches trusted Anthropic/Claude request IDs across
	// first-party (req_<alnum{16+}>), Vertex AI (req_vrtx_<alnum{16+}>), and AWS
	// Bedrock (req_bdrk_<alnum{16+}>).
	claudeRequestIDPattern = regexp.MustCompile(`^req_(?:(?:vrtx|bdrk)_)?[A-Za-z0-9]{16,}$`)
)

// NormalizeATIFFileFormat enforces a closed allowlist of safe ATIF file_format
// values ("json", "jsonl"). Unknown or empty values fall back to "json" so
// untrusted metadata can never inject path traversal or arbitrary extensions.
func NormalizeATIFFileFormat(raw string) string {
	switch raw {
	case ATIFFileFormatJSONL:
		return ATIFFileFormatJSONL
	default:
		return ATIFFileFormatJSON
	}
}

// IsTrustedClaudeRequestID reports whether raw matches the trusted Claude
// request ID shape across first-party, Vertex AI, and AWS Bedrock responses
// and fits within MaxClaudeRequestIDBytes. Both Track 1 (sciontool telemetry)
// and Track 2 (Claude trajectory converter) use this single gate so per-rid1
// reconciliation stays consistent.
func IsTrustedClaudeRequestID(raw string) bool {
	return len(raw) <= MaxClaudeRequestIDBytes && claudeRequestIDPattern.MatchString(raw)
}

// ValidateParserVersion checks that parserVersion matches ^[a-z0-9-]+-[0-9]+$.
func ValidateParserVersion(parserVersion string) error {
	if !parserVersionPattern.MatchString(parserVersion) {
		return fmt.Errorf("invalid parser_version %q: must match ^[a-z0-9-]+-[0-9]+$", parserVersion)
	}
	return nil
}

// LengthPrefixedHash hashes parts unambiguously with SHA-256: each part is
// preceded by its decimal byte length and a colon, so no concatenation of
// different part lists can collide.
func LengthPrefixedHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:", len(p))
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NativeRequestIDHash computes the Track 1 / Track 2 canonical "rid1:" hashed
// request identifier from (scope, event, id). Returns "" when id is empty.
func NativeRequestIDHash(scope, event, id string) string {
	if id == "" {
		return ""
	}
	return "rid1:" + LengthPrefixedHash(scope, event, id)
}

// NativeRequestIDHashForHarness computes the canonical "rid1:" hash for a
// harness's raw native request ID using the harness trajectory registry's
// declared Track 1 scope and event inputs. Returns "" when rawID is empty or
// when the harness registry entry does not declare Track 1 scope/event inputs.
func NativeRequestIDHashForHarness(harness, rawID string) string {
	if rawID == "" {
		return ""
	}
	if spec, ok := HarnessTrajectorySpecFor(harness); ok && spec.RequestIDScope != "" && spec.RequestIDEvent != "" {
		return NativeRequestIDHash(spec.RequestIDScope, spec.RequestIDEvent, rawID)
	}
	return ""
}

// TrajectoryArtifactRule describes one allow-listed home-relative root, file
// suffix, optional path pattern, and capture kind for a harness's native
// trajectory artifacts.
type TrajectoryArtifactRule struct {
	Root   string
	Suffix string
	Kind   string
	// PathPattern is an optional slash-separated glob pattern (path.Match
	// syntax) matched against the path relative to Root (e.g.
	// "*/.system_generated/logs/transcript_full.jsonl" or "opencode.db").
	PathPattern string
	// SnapshotMinInterval bounds how frequently snapshot/export artifacts are
	// re-captured during periodic rounds (default 5m when <= 0).
	SnapshotMinInterval time.Duration
	// ExportCommand is an argv template with "{out}" as the output-path
	// placeholder, required for Kind == TrajectoryArtifactKindExport. Executed
	// directly without a shell.
	ExportCommand []string
	// AllowedTables, when non-empty on a TrajectoryArtifactKindSnapshot rule,
	// restricts SQLite snapshots to a fresh database containing ONLY the named
	// tables (default-deny). Table-filtered rules emit snapshot_method
	// "allowlist_copy" and are never raw-copied by host broker harvest.
	AllowedTables []string
}

// HarnessTrajectorySpec is the single Go registry entry for a harness's
// allow-listed trajectory roots, built-in converter parser version, and
// Track 1 request-ID hashing inputs (contract v1 D2, contract v2 §B).
type HarnessTrajectorySpec struct {
	Harness string
	Rules   []TrajectoryArtifactRule
	// ConverterParserVersion is the parser_version produced by the built-in
	// converter for this harness (e.g. "claude-1"), or "" if no built-in
	// converter exists yet.
	ConverterParserVersion string
	RequestIDScope         string
	RequestIDEvent         string
}

var harnessTrajectoryRegistry = map[string]HarnessTrajectorySpec{
	"claude": {
		Harness: "claude",
		Rules: []TrajectoryArtifactRule{
			{
				Root:   ".claude/projects",
				Suffix: ".jsonl",
				Kind:   TrajectoryArtifactKindJSONLAppend,
			},
		},
		ConverterParserVersion: "claude-1",
		RequestIDScope:         ClaudeRequestIDScope,
		RequestIDEvent:         ClaudeRequestIDEvent,
	},
	"codex": {
		Harness: "codex",
		Rules: []TrajectoryArtifactRule{
			{
				Root:   ".codex/sessions",
				Suffix: ".jsonl",
				Kind:   TrajectoryArtifactKindJSONLAppend,
			},
		},
		ConverterParserVersion: "codex-1",
	},
	"gemini-cli": {
		Harness: "gemini-cli",
		Rules: []TrajectoryArtifactRule{
			{
				Root:        ".gemini/tmp",
				Suffix:      ".jsonl",
				PathPattern: "*/chats/session-*.jsonl",
				Kind:        TrajectoryArtifactKindJSONLAppend,
			},
		},
		ConverterParserVersion: "gemini-cli-1",
	},
	"pi": {
		Harness: "pi",
		Rules: []TrajectoryArtifactRule{
			{
				Root:   ".pi/agent/sessions",
				Suffix: ".jsonl",
				Kind:   TrajectoryArtifactKindJSONLAppend,
			},
		},
		ConverterParserVersion: "pi-1",
	},
	"antigravity": {
		Harness: "antigravity",
		Rules: []TrajectoryArtifactRule{
			{
				Root:                ".gemini/antigravity-cli/conversations",
				Suffix:              ".db",
				PathPattern:         "*.db",
				Kind:                TrajectoryArtifactKindSnapshot,
				SnapshotMinInterval: DefaultTrajectorySnapshotMinInterval,
			},
			{
				Root:        ".gemini/antigravity-cli/brain",
				Suffix:      ".jsonl",
				PathPattern: "*/.system_generated/logs/transcript_full.jsonl",
				Kind:        TrajectoryArtifactKindJSONLAppend,
			},
		},
		ConverterParserVersion: "antigravity-1",
	},
	"opencode": {
		Harness: "opencode",
		Rules: []TrajectoryArtifactRule{
			{
				Root:                ".local/share/opencode",
				Suffix:              ".db",
				PathPattern:         "opencode.db",
				Kind:                TrajectoryArtifactKindSnapshot,
				SnapshotMinInterval: DefaultTrajectorySnapshotMinInterval,
				AllowedTables: []string{
					"session_v2",
					"session_message",
					"session_part",
				},
			},
		},
		ConverterParserVersion: "opencode-1",
	},
	"muse-code": {
		Harness: "muse-code",
		Rules: []TrajectoryArtifactRule{
			{
				Root:   ".local/share/muse/sessions",
				Suffix: ".jsonl",
				Kind:   TrajectoryArtifactKindJSONLAppend,
			},
		},
		ConverterParserVersion: "muse-code-1",
	},
}

// HarnessTrajectorySpecFor returns a defensive copy of the built-in trajectory
// specification for harness, or (zero, false) if the harness is not registered.
func HarnessTrajectorySpecFor(harness string) (HarnessTrajectorySpec, bool) {
	spec, ok := harnessTrajectoryRegistry[harness]
	if !ok {
		return HarnessTrajectorySpec{}, false
	}
	rulesCopy := make([]TrajectoryArtifactRule, len(spec.Rules))
	for i, r := range spec.Rules {
		if len(r.ExportCommand) > 0 {
			cmdCopy := make([]string, len(r.ExportCommand))
			copy(cmdCopy, r.ExportCommand)
			r.ExportCommand = cmdCopy
		}
		if len(r.AllowedTables) > 0 {
			tablesCopy := make([]string, len(r.AllowedTables))
			copy(tablesCopy, r.AllowedTables)
			r.AllowedTables = tablesCopy
		}
		rulesCopy[i] = r
	}
	spec.Rules = rulesCopy
	return spec, true
}

// RegisteredHarnessTrajectorySpecs returns defensive copies of all built-in
// harness trajectory specifications sorted by Harness name.
func RegisteredHarnessTrajectorySpecs() []HarnessTrajectorySpec {
	names := make([]string, 0, len(harnessTrajectoryRegistry))
	for h := range harnessTrajectoryRegistry {
		names = append(names, h)
	}
	sort.Strings(names)
	out := make([]HarnessTrajectorySpec, 0, len(names))
	for _, h := range names {
		if spec, ok := HarnessTrajectorySpecFor(h); ok {
			out = append(out, spec)
		}
	}
	return out
}

// UsageRecordInput is the validated input form of a converter "usage_record"
// stdout line before enrichment (contract §3).
type UsageRecordInput struct {
	SessionID            string `json:"session_id,omitempty"`
	NativeRequestIDRaw   string `json:"native_request_id_raw,omitempty"`
	DedupeKey            string `json:"dedupe_key"`
	EventTS              string `json:"event_ts"`
	Model                string `json:"model,omitempty"`
	ModelSource          string `json:"model_source,omitempty"`
	ServiceTier          string `json:"service_tier,omitempty"`
	Status               string `json:"status"`
	Calls                int64  `json:"calls"`
	Input                *int64 `json:"input,omitempty"`
	Output               *int64 `json:"output,omitempty"`
	CacheRead            *int64 `json:"cache_read,omitempty"`
	CacheWrite           *int64 `json:"cache_write,omitempty"`
	CacheWrite1h         *int64 `json:"cache_write_1h,omitempty"`
	Reasoning            *int64 `json:"reasoning,omitempty"`
	InputDerivation      string `json:"input_derivation,omitempty"`
	TokenStatus          string `json:"token_status"`
	ReportedCostMicros   *int64 `json:"reported_cost_micros,omitempty"`
	ReportedCostCurrency string `json:"reported_cost_currency,omitempty"`
	ReportedCostSource   string `json:"reported_cost_source,omitempty"`
	IsSubagent           bool   `json:"is_subagent,omitempty"`
	SubagentID           string `json:"subagent_id,omitempty"`
}

// UsageRecord is the enriched L1 usage record written to usage_records JSONL
// chunks before Hub attribution stamping (contract §3, §5). It never carries
// NativeRequestIDRaw.
type UsageRecord struct {
	SchemaVersion        int    `json:"schema_version"`
	Harness              string `json:"harness"`
	ParserVersion        string `json:"parser_version"`
	SessionID            string `json:"session_id,omitempty"`
	DedupeKey            string `json:"dedupe_key"`
	NativeRequestID      string `json:"native_request_id,omitempty"`
	EventTS              string `json:"event_ts"`
	CaptureTS            string `json:"capture_ts"`
	Model                string `json:"model,omitempty"`
	ModelSource          string `json:"model_source,omitempty"`
	ServiceTier          string `json:"service_tier,omitempty"`
	Status               string `json:"status"`
	Calls                int64  `json:"calls"`
	Input                *int64 `json:"input,omitempty"`
	Output               *int64 `json:"output,omitempty"`
	CacheRead            *int64 `json:"cache_read,omitempty"`
	CacheWrite           *int64 `json:"cache_write,omitempty"`
	CacheWrite1h         *int64 `json:"cache_write_1h,omitempty"`
	Reasoning            *int64 `json:"reasoning,omitempty"`
	ContextInputTotal    *int64 `json:"context_input_total,omitempty"`
	InputDerivation      string `json:"input_derivation,omitempty"`
	TokenStatus          string `json:"token_status"`
	ReportedCostMicros   *int64 `json:"reported_cost_micros,omitempty"`
	ReportedCostCurrency string `json:"reported_cost_currency,omitempty"`
	ReportedCostSource   string `json:"reported_cost_source,omitempty"`
	IsSubagent           bool   `json:"is_subagent,omitempty"`
	SubagentID           string `json:"subagent_id,omitempty"`
}

// checkedContextInputTotal computes input + cache_read + cache_write with
// int64 overflow detection. Returns (0, false, nil) when all three are nil.
func checkedContextInputTotal(input, cacheRead, cacheWrite *int64) (int64, bool, error) {
	if input == nil && cacheRead == nil && cacheWrite == nil {
		return 0, false, nil
	}
	var total int64
	for _, p := range []*int64{input, cacheRead, cacheWrite} {
		if p == nil {
			continue
		}
		if *p < 0 {
			return 0, false, errors.New("context_input_total component is negative")
		}
		if total > math.MaxInt64-*p {
			return 0, false, errors.New("context_input_total overflows int64")
		}
		total += *p
	}
	return total, true, nil
}

// EnrichUsageRecord converts a validated UsageRecordInput into an enriched
// UsageRecord, hashing NativeRequestIDRaw via NativeRequestIDHashForHarness
// and computing ContextInputTotal = input + cache_read + cache_write.
func EnrichUsageRecord(in UsageRecordInput, harness, parserVersion string, captureTS time.Time) UsageRecord {
	rec := UsageRecord{
		SchemaVersion:        TrajectoryL1UsageSchemaVersion,
		Harness:              harness,
		ParserVersion:        parserVersion,
		SessionID:            in.SessionID,
		DedupeKey:            in.DedupeKey,
		NativeRequestID:      NativeRequestIDHashForHarness(harness, in.NativeRequestIDRaw),
		EventTS:              in.EventTS,
		CaptureTS:            captureTS.UTC().Format(time.RFC3339Nano),
		Model:                in.Model,
		ModelSource:          in.ModelSource,
		ServiceTier:          in.ServiceTier,
		Status:               in.Status,
		Calls:                in.Calls,
		Input:                cloneInt64Ptr(in.Input),
		Output:               cloneInt64Ptr(in.Output),
		CacheRead:            cloneInt64Ptr(in.CacheRead),
		CacheWrite:           cloneInt64Ptr(in.CacheWrite),
		CacheWrite1h:         cloneInt64Ptr(in.CacheWrite1h),
		Reasoning:            cloneInt64Ptr(in.Reasoning),
		InputDerivation:      in.InputDerivation,
		TokenStatus:          in.TokenStatus,
		ReportedCostMicros:   cloneInt64Ptr(in.ReportedCostMicros),
		ReportedCostCurrency: in.ReportedCostCurrency,
		ReportedCostSource:   in.ReportedCostSource,
		IsSubagent:           in.IsSubagent,
		SubagentID:           in.SubagentID,
	}
	if total, ok, err := checkedContextInputTotal(in.Input, in.CacheRead, in.CacheWrite); err == nil && ok {
		rec.ContextInputTotal = &total
	}
	return rec
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ParseErrorSummary records dropped/invalid lines for a session (contract §3).
type ParseErrorSummary struct {
	Count      int    `json:"count"`
	FirstError string `json:"first_error,omitempty"`
}

// ATIFAgent represents the Harbor ATIF-v1.8 root agent object.
type ATIFAgent struct {
	Name      string         `json:"name"`
	Version   string         `json:"version,omitempty"`
	ModelName string         `json:"model_name,omitempty"`
	Extra     map[string]any `json:"extra,omitempty"`
}

// SessionMeta describes per-session metadata emitted by a converter and
// augmented with parse error counts and status (contract §2–§4).
type SessionMeta struct {
	SessionID          string             `json:"session_id"`
	NativeRelativePath string             `json:"native_relative_path"`
	Agent              ATIFAgent          `json:"agent"`
	IsSubagent         bool               `json:"is_subagent"`
	ParentSessionID    *string            `json:"parent_session_id,omitempty"`
	Stats              map[string]any     `json:"stats,omitempty"`
	ParseError         *ParseErrorSummary `json:"parse_error,omitempty"`
	NormalizeStatus    string             `json:"normalize_status,omitempty"`
	StepCount          int                `json:"step_count,omitempty"`
}

// SessionMetaV2 describes per-session metadata emitted by an ATIF-v2.0
// converter (interface_version 2) and augmented with parse error counts and
// status.
type SessionMetaV2 struct {
	SessionID          string                         `json:"session_id"`
	TrajectoryID       string                         `json:"trajectory_id"`
	NativeRelativePath string                         `json:"native_relative_path"`
	Agent              atifv2.AgentMetadata           `json:"agent"`
	Environments       []atifv2.EnvironmentDefinition `json:"environments,omitempty"`
	IsSubagent         bool                           `json:"is_subagent"`
	ParentSessionID    *string                        `json:"parent_session_id,omitempty"`
	Stats              map[string]any                 `json:"stats,omitempty"`
	ParseError         *ParseErrorSummary             `json:"parse_error,omitempty"`
	NormalizeStatus    string                         `json:"normalize_status,omitempty"`
	StepCount          int                            `json:"step_count,omitempty"`
}

// ATIFV2StepLine is the validated form of a converter "atif_v2_step" stdout
// JSONL envelope line (interface_version 2).
type ATIFV2StepLine struct {
	SessionID    string          `json:"session_id"`
	TrajectoryID string          `json:"trajectory_id"`
	Step         *atifv2.Step    `json:"step"`
	RawStep      json.RawMessage `json:"-"`
}

// ATIFStepMetrics is the minimal typed view of ATIF-v1.8 Step.metrics checked
// by the Go trust-boundary validator (contract §3).
type ATIFStepMetrics struct {
	PromptTokens     *int64                     `json:"prompt_tokens,omitempty"`
	CompletionTokens *int64                     `json:"completion_tokens,omitempty"`
	CachedTokens     *int64                     `json:"cached_tokens,omitempty"`
	CostUSD          *float64                   `json:"cost_usd,omitempty"`
	Extra            map[string]json.RawMessage `json:"extra,omitempty"`
}

// ATIFStep is the minimal typed view of an ATIF-v1.8 Step checked by Go
// (contract §3). Raw holds the original validated JSON object so fields not
// inspected by Go (tool_calls, observation, reasoning_content, etc.) are
// preserved verbatim when building the ATIF trajectory.
type ATIFStep struct {
	StepID  int                        `json:"step_id"`
	Source  string                     `json:"source"`
	Message json.RawMessage            `json:"message"`
	Metrics *ATIFStepMetrics           `json:"metrics,omitempty"`
	Extra   map[string]json.RawMessage `json:"extra,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// ATIFFinalMetrics summarizes token and step totals at the root of an
// ATIF-v1.8 Trajectory.
type ATIFFinalMetrics struct {
	TotalPromptTokens     int64    `json:"total_prompt_tokens,omitempty"`
	TotalCompletionTokens int64    `json:"total_completion_tokens,omitempty"`
	TotalCachedTokens     int64    `json:"total_cached_tokens,omitempty"`
	TotalCostUSD          *float64 `json:"total_cost_usd,omitempty"`
	TotalSteps            int      `json:"total_steps,omitempty"`
}

// ATIFTrajectory is the Harbor ATIF-v1.8 Trajectory document assembled from
// validated steps (contract §5).
type ATIFTrajectory struct {
	SchemaVersion string            `json:"schema_version"`
	SessionID     string            `json:"session_id"`
	Agent         ATIFAgent         `json:"agent"`
	Steps         []json.RawMessage `json:"steps"`
	FinalMetrics  *ATIFFinalMetrics `json:"final_metrics,omitempty"`
}

// RunInventoryChunk is one usage_records chunk entry inside RunInventory.
type RunInventoryChunk struct {
	ChunkID          string `json:"chunk_id"`
	ExpectedRowCount int    `json:"expected_row_count"`
	SHA256           string `json:"sha256"`
}

// RunInventory is the cumulative L1 release inventory for (run_id, parser_version)
// (contract §5).
type RunInventory struct {
	SchemaVersion int                 `json:"schema_version"`
	RunID         string              `json:"run_id"`
	ParserVersion string              `json:"parser_version"`
	InventorySeq  int                 `json:"inventory_seq"`
	Chunks        []RunInventoryChunk `json:"chunks"`
	Final         bool                `json:"final"`
}

// usageRecordAllowedFields is the closed allowlist of input fields accepted on
// a converter usage_record line (contract §3).
var usageRecordAllowedFields = map[string]struct{}{
	"type":                   {},
	"session_id":             {},
	"native_request_id_raw":  {},
	"dedupe_key":             {},
	"event_ts":               {},
	"model":                  {},
	"model_source":           {},
	"service_tier":           {},
	"status":                 {},
	"calls":                  {},
	"input":                  {},
	"output":                 {},
	"cache_read":             {},
	"cache_write":            {},
	"cache_write_1h":         {},
	"reasoning":              {},
	"input_derivation":       {},
	"token_status":           {},
	"reported_cost_micros":   {},
	"reported_cost_currency": {},
	"reported_cost_source":   {},
	"is_subagent":            {},
	"subagent_id":            {},
}

// usageRecordDimensionFields are attribution dimension fields owned by the Hub
// that are stripped and counted (not trusted) if emitted by a converter
// (contract §3, §6).
var usageRecordDimensionFields = map[string]struct{}{
	"hub_id":                {},
	"origin_hub_id":         {},
	"project_id":            {},
	"billing_user_id":       {},
	"agent_id":              {},
	"agent_slug":            {},
	"parent_agent_id":       {},
	"run_id":                {},
	"launch_id":             {},
	"harness_config":        {},
	"harness_config_digest": {},
	"template":              {},
	"template_digest":       {},
	"labels":                {},
}

// sessionMetaAllowedFields is the closed allowlist of top-level fields on a
// converter session_meta line.
var sessionMetaAllowedFields = map[string]struct{}{
	"type":                 {},
	"session_id":           {},
	"native_relative_path": {},
	"agent":                {},
	"is_subagent":          {},
	"parent_session_id":    {},
	"stats":                {},
}

// sessionMetaV2AllowedFields is the closed allowlist of top-level fields on an
// ATIF-v2.0 converter session_meta line.
var sessionMetaV2AllowedFields = map[string]struct{}{
	"type":                 {},
	"session_id":           {},
	"trajectory_id":        {},
	"native_relative_path": {},
	"agent":                {},
	"environments":         {},
	"is_subagent":          {},
	"parent_session_id":    {},
	"stats":                {},
}

// atifV2StepEnvelopeAllowedFields is the closed allowlist of fields on an
// atif_v2_step stdout JSONL envelope line.
var atifV2StepEnvelopeAllowedFields = map[string]struct{}{
	"type":          {},
	"session_id":    {},
	"trajectory_id": {},
	"step":          {},
}

// atifV2ScionExtensionNamespace is the reserved reverse-DNS extension
// namespace owned by the Hub/L1 stamper on ATIF-v2.0 trajectories.
const atifV2ScionExtensionNamespace = "io.scion.trajectory"

// atifAgentAllowedFields is the closed allowlist of fields on ATIFAgent.
var atifAgentAllowedFields = map[string]struct{}{
	"name":       {},
	"version":    {},
	"model_name": {},
	"extra":      {},
}

// atifStepEnvelopeAllowedFields is the closed allowlist of fields on an
// atif_step stdout JSONL envelope line.
var atifStepEnvelopeAllowedFields = map[string]struct{}{
	"type":       {},
	"session_id": {},
	"step":       {},
}

// atifExtraScionTokenKeys are the non-negative int (or null) token fields
// allowed inside extra.scion (contract §3, design §5.4).
var atifExtraScionTokenKeys = map[string]struct{}{
	"input":          {},
	"output":         {},
	"cache_read":     {},
	"cache_write":    {},
	"cache_write_1h": {},
	"reasoning":      {},
}

// atifExtraScionStringKeys are the string (or null) metadata fields allowed
// inside extra.scion (contract §3, design §5.4).
var atifExtraScionStringKeys = map[string]struct{}{
	"service_tier":      {},
	"dedupe_key":        {},
	"native_request_id": {},
}

// ValidateUsageRecordLine validates one JSONL usage_record line emitted by a
// converter against contract §3:
//   - line length <= MaxNormalizerLineBytes (1 MiB)
//   - dimension fields are stripped and counted (returned in strippedDims; 0 on error)
//   - any other unknown field (including prompt/tool payload fields) is an error
//   - dedupe_key must start with "<harness>:"
//   - event_ts must be valid RFC3339/RFC3339Nano
//   - status must be "ok" or "error"
//   - calls must be an integer >= 1
//   - token fields and reported_cost_micros must be null or non-negative integers
//   - context_input_total (input + cache_read + cache_write) must not overflow int64
//   - input_derivation must be "", "reported", or "derived"
//   - token_status must be a known TokenStatus* constant
func ValidateUsageRecordLine(line []byte, harness string) (UsageRecordInput, int, error) {
	if len(line) > MaxNormalizerLineBytes {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record line exceeds maximum size of %d bytes", MaxNormalizerLineBytes)
	}
	if harness == "" {
		return UsageRecordInput{}, 0, errors.New("harness is required")
	}

	rawObj, err := decodeJSONObjectStrict(line)
	if err != nil {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: %w", err)
	}

	var strippedDims int
	cleaned := make(map[string]json.RawMessage, len(rawObj))
	for _, k := range sortedRawMapKeys(rawObj) {
		v := rawObj[k]
		if _, isDim := usageRecordDimensionFields[k]; isDim {
			strippedDims++
			continue
		}
		if _, allowed := usageRecordAllowedFields[k]; !allowed {
			return UsageRecordInput{}, 0, fmt.Errorf("usage_record: disallowed field %q", k)
		}
		if k == "type" {
			var typ string
			if err := json.Unmarshal(v, &typ); err != nil || typ != "usage_record" {
				return UsageRecordInput{}, 0, errors.New("usage_record: invalid type field")
			}
			continue
		}
		cleaned[k] = v
	}

	// Verify integer fields before struct unmarshaling so floats like 1.5 or
	// negative values are rejected cleanly with exact field names.
	callsVal, callsPresent, err := parseStrictInt64Field(cleaned, "calls")
	if err != nil {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: %w", err)
	}
	if !callsPresent || callsVal == nil || *callsVal < 1 {
		return UsageRecordInput{}, 0, errors.New("usage_record: calls must be an integer >= 1")
	}

	for _, name := range []string{"input", "output", "cache_read", "cache_write", "cache_write_1h", "reasoning", "reported_cost_micros"} {
		val, _, err := parseStrictInt64Field(cleaned, name)
		if err != nil {
			return UsageRecordInput{}, 0, fmt.Errorf("usage_record: %w", err)
		}
		if val != nil && *val < 0 {
			return UsageRecordInput{}, 0, fmt.Errorf("usage_record: %s must be non-negative (got %d)", name, *val)
		}
	}

	cleanedBytes, err := json.Marshal(cleaned)
	if err != nil {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: re-encode: %w", err)
	}
	var rec UsageRecordInput
	dec := json.NewDecoder(bytes.NewReader(cleanedBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: decode: %w", err)
	}

	if _, _, err := checkedContextInputTotal(rec.Input, rec.CacheRead, rec.CacheWrite); err != nil {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: %w", err)
	}

	prefix := harness + ":"
	if !strings.HasPrefix(rec.DedupeKey, prefix) || len(rec.DedupeKey) == len(prefix) {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: dedupe_key %q must start with %q", rec.DedupeKey, prefix)
	}
	if rec.EventTS == "" {
		return UsageRecordInput{}, 0, errors.New("usage_record: event_ts is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, rec.EventTS); err != nil {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: invalid event_ts %q: %w", rec.EventTS, err)
	}
	if rec.Status != UsageRecordStatusOK && rec.Status != UsageRecordStatusError {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: status %q must be %q or %q", rec.Status, UsageRecordStatusOK, UsageRecordStatusError)
	}
	if rec.InputDerivation != "" && rec.InputDerivation != InputDerivationReported && rec.InputDerivation != InputDerivationDerived {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: invalid input_derivation %q", rec.InputDerivation)
	}
	if !ValidTokenStatus(rec.TokenStatus) {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: invalid token_status %q", rec.TokenStatus)
	}
	if rec.ModelSource != "" && rec.ModelSource != ModelSourceEvent && rec.ModelSource != ModelSourceConfigured && rec.ModelSource != ModelSourceUnknown {
		return UsageRecordInput{}, 0, fmt.Errorf("usage_record: invalid model_source %q", rec.ModelSource)
	}

	return rec, strippedDims, nil
}

// ValidateSessionMetaLine validates one JSONL session_meta line emitted by a
// converter:
//   - line length <= MaxNormalizerLineBytes (1 MiB)
//   - closed top-level field allowlist (type, session_id, native_relative_path,
//     agent, is_subagent, parent_session_id, stats)
//   - closed agent field allowlist (name, version, model_name, extra)
//   - strips and counts any keys under agent.extra.scion (Hub stamps attribution)
//   - caps serialized stats object size at MaxSessionMetaStatsBytes (64 KiB)
//   - validates native_relative_path against the harness registry
//
// Returns 0 for strippedScionKeys on any error.
func ValidateSessionMetaLine(line []byte, harness string) (SessionMeta, int, error) {
	if len(line) > MaxNormalizerLineBytes {
		return SessionMeta{}, 0, fmt.Errorf("session_meta line exceeds maximum size of %d bytes", MaxNormalizerLineBytes)
	}
	if harness == "" {
		return SessionMeta{}, 0, errors.New("harness is required")
	}

	rawObj, err := decodeJSONObjectStrict(line)
	if err != nil {
		return SessionMeta{}, 0, fmt.Errorf("session_meta: %w", err)
	}

	for _, k := range sortedRawMapKeys(rawObj) {
		v := rawObj[k]
		if _, allowed := sessionMetaAllowedFields[k]; !allowed {
			return SessionMeta{}, 0, fmt.Errorf("session_meta: disallowed field %q", k)
		}
		if k == "type" {
			var typ string
			if err := json.Unmarshal(v, &typ); err != nil || typ != "session_meta" {
				return SessionMeta{}, 0, errors.New("session_meta: invalid type field")
			}
		}
	}

	sessionID, err := parseRequiredString(rawObj, "session_id")
	if err != nil {
		return SessionMeta{}, 0, fmt.Errorf("session_meta: %w", err)
	}
	relPath, err := parseRequiredString(rawObj, "native_relative_path")
	if err != nil {
		return SessionMeta{}, 0, fmt.Errorf("session_meta: %w", err)
	}
	if err := ValidateTrajectoryRelativePath(harness, relPath); err != nil {
		return SessionMeta{}, 0, fmt.Errorf("session_meta: %w", err)
	}

	agentRaw, ok := rawObj["agent"]
	if !ok || isJSONNull(agentRaw) {
		return SessionMeta{}, 0, errors.New("session_meta: agent is required")
	}
	agent, strippedScion, err := validateSessionMetaAgent(agentRaw)
	if err != nil {
		return SessionMeta{}, 0, fmt.Errorf("session_meta: %w", err)
	}

	var isSubagent bool
	if subRaw, has := rawObj["is_subagent"]; has && !isJSONNull(subRaw) {
		if err := json.Unmarshal(subRaw, &isSubagent); err != nil {
			return SessionMeta{}, 0, fmt.Errorf("session_meta: is_subagent must be a boolean")
		}
	}

	var parentSessionID *string
	if pRaw, has := rawObj["parent_session_id"]; has && !isJSONNull(pRaw) {
		var p string
		if err := json.Unmarshal(pRaw, &p); err != nil {
			return SessionMeta{}, 0, fmt.Errorf("session_meta: parent_session_id must be a string or null")
		}
		parentSessionID = &p
	}
	if !isSubagent && parentSessionID != nil {
		return SessionMeta{}, 0, errors.New("session_meta: parent_session_id must be null when is_subagent is false")
	}
	if isSubagent && (parentSessionID == nil || *parentSessionID == "") {
		return SessionMeta{}, 0, errors.New("session_meta: parent_session_id is required when is_subagent is true")
	}

	var stats map[string]any
	if statsRaw, has := rawObj["stats"]; has && !isJSONNull(statsRaw) {
		trimmed := bytes.TrimSpace(statsRaw)
		if len(trimmed) > MaxSessionMetaStatsBytes {
			return SessionMeta{}, 0, fmt.Errorf("session_meta: stats exceeds maximum size of %d bytes", MaxSessionMetaStatsBytes)
		}
		if _, err := decodeJSONObjectStrict(trimmed); err != nil {
			return SessionMeta{}, 0, fmt.Errorf("session_meta: stats: %w", err)
		}
		if err := json.Unmarshal(trimmed, &stats); err != nil {
			return SessionMeta{}, 0, fmt.Errorf("session_meta: stats decode: %w", err)
		}
	}

	return SessionMeta{
		SessionID:          sessionID,
		NativeRelativePath: relPath,
		Agent:              agent,
		IsSubagent:         isSubagent,
		ParentSessionID:    parentSessionID,
		Stats:              stats,
	}, strippedScion, nil
}

func validateSessionMetaAgent(agentRaw []byte) (ATIFAgent, int, error) {
	obj, err := decodeJSONObjectStrict(agentRaw)
	if err != nil {
		return ATIFAgent{}, 0, fmt.Errorf("agent: %w", err)
	}
	for _, k := range sortedRawMapKeys(obj) {
		if _, allowed := atifAgentAllowedFields[k]; !allowed {
			return ATIFAgent{}, 0, fmt.Errorf("agent: disallowed field %q", k)
		}
	}

	name, err := parseRequiredString(obj, "name")
	if err != nil {
		return ATIFAgent{}, 0, fmt.Errorf("agent: %w", err)
	}
	version, err := parseOptionalString(obj, "version")
	if err != nil {
		return ATIFAgent{}, 0, fmt.Errorf("agent: %w", err)
	}
	modelName, err := parseOptionalString(obj, "model_name")
	if err != nil {
		return ATIFAgent{}, 0, fmt.Errorf("agent: %w", err)
	}

	var (
		extra         map[string]any
		strippedScion int
	)
	if extraRaw, has := obj["extra"]; has && !isJSONNull(extraRaw) {
		extraObj, err := decodeJSONObjectStrict(extraRaw)
		if err != nil {
			return ATIFAgent{}, 0, fmt.Errorf("agent.extra: %w", err)
		}
		for _, k := range sortedRawMapKeys(extraObj) {
			scionRaw := extraObj[k]
			if !strings.EqualFold(k, "scion") {
				continue
			}
			if !isJSONNull(scionRaw) {
				scionObj, err := decodeJSONObjectStrict(scionRaw)
				if err != nil {
					return ATIFAgent{}, 0, fmt.Errorf("agent.extra.%s: %w", k, err)
				}
				strippedScion += len(scionObj)
			}
			delete(extraObj, k)
		}
		if len(extraObj) > 0 {
			extra = make(map[string]any, len(extraObj))
			for _, k := range sortedRawMapKeys(extraObj) {
				var decoded any
				if err := json.Unmarshal(extraObj[k], &decoded); err != nil {
					return ATIFAgent{}, 0, fmt.Errorf("agent.extra.%s: %w", k, err)
				}
				extra[k] = decoded
			}
		}
	}

	return ATIFAgent{
		Name:      name,
		Version:   version,
		ModelName: modelName,
		Extra:     extra,
	}, strippedScion, nil
}

// ValidateATIFStepLine validates one full JSONL atif_step envelope line
// (`{"type":"atif_step","session_id":"...","step":{...}}`), enforcing the
// 1 MiB line size cap on the whole line, strict envelope fields, and
// ValidateATIFStep on the inner step object.
func ValidateATIFStepLine(line []byte, prevStepID int) (string, ATIFStep, error) {
	if len(line) > MaxNormalizerLineBytes {
		return "", ATIFStep{}, fmt.Errorf("atif_step line exceeds maximum size of %d bytes", MaxNormalizerLineBytes)
	}
	obj, err := decodeJSONObjectStrict(line)
	if err != nil {
		return "", ATIFStep{}, fmt.Errorf("atif_step line: %w", err)
	}
	for _, k := range sortedRawMapKeys(obj) {
		if _, allowed := atifStepEnvelopeAllowedFields[k]; !allowed {
			return "", ATIFStep{}, fmt.Errorf("atif_step line: disallowed envelope field %q", k)
		}
	}
	typ, err := parseRequiredString(obj, "type")
	if err != nil || typ != "atif_step" {
		return "", ATIFStep{}, errors.New("atif_step line: type must be \"atif_step\"")
	}
	sessionID, err := parseRequiredString(obj, "session_id")
	if err != nil {
		return "", ATIFStep{}, fmt.Errorf("atif_step line: %w", err)
	}
	stepRaw, ok := obj["step"]
	if !ok || isJSONNull(stepRaw) {
		return "", ATIFStep{}, errors.New("atif_step line: step is required")
	}
	step, err := ValidateATIFStep(stepRaw, prevStepID)
	if err != nil {
		return "", ATIFStep{}, err
	}
	return sessionID, step, nil
}

// ValidateATIFV2StepLine validates one full JSONL atif_v2_step envelope line
// (`{"type":"atif_v2_step","session_id":"...","trajectory_id":"...","step":{...}}`),
// enforcing the 1 MiB line size cap on the whole line, strict envelope fields,
// ATIF-v2.0 schema & semantic validation via pkg/trajectory/atif/v2, and
// strictly increasing step_id > prevStepID.
func ValidateATIFV2StepLine(line []byte, prevStepID int) (ATIFV2StepLine, error) {
	if len(line) > MaxNormalizerLineBytes {
		return ATIFV2StepLine{}, fmt.Errorf("atif_v2_step line exceeds maximum size of %d bytes", MaxNormalizerLineBytes)
	}
	obj, err := decodeJSONObjectStrict(line)
	if err != nil {
		return ATIFV2StepLine{}, fmt.Errorf("atif_v2_step line: %w", err)
	}
	for _, k := range sortedRawMapKeys(obj) {
		if _, allowed := atifV2StepEnvelopeAllowedFields[k]; !allowed {
			return ATIFV2StepLine{}, fmt.Errorf("atif_v2_step line: disallowed envelope field %q", k)
		}
	}
	typ, err := parseRequiredString(obj, "type")
	if err != nil || typ != "atif_v2_step" {
		return ATIFV2StepLine{}, errors.New("atif_v2_step line: type must be \"atif_v2_step\"")
	}
	sessionID, err := parseRequiredString(obj, "session_id")
	if err != nil {
		return ATIFV2StepLine{}, fmt.Errorf("atif_v2_step line: %w", err)
	}
	trajectoryID, err := parseRequiredString(obj, "trajectory_id")
	if err != nil {
		return ATIFV2StepLine{}, fmt.Errorf("atif_v2_step line: %w", err)
	}
	stepRaw, ok := obj["step"]
	if !ok || isJSONNull(stepRaw) {
		return ATIFV2StepLine{}, errors.New("atif_v2_step line: step is required")
	}
	if err := atifv2.ValidateStepJSON(stepRaw); err != nil {
		return ATIFV2StepLine{}, fmt.Errorf("atif_v2_step line: %w", err)
	}
	step, err := atifv2.ParseStep(stepRaw)
	if err != nil {
		return ATIFV2StepLine{}, fmt.Errorf("atif_v2_step line: %w", err)
	}
	if step.StepID <= prevStepID {
		return ATIFV2StepLine{}, fmt.Errorf("atif_v2_step line: step_id %d must be strictly greater than previous step_id %d", step.StepID, prevStepID)
	}
	return ATIFV2StepLine{
		SessionID:    sessionID,
		TrajectoryID: trajectoryID,
		Step:         step,
		RawStep:      append(json.RawMessage(nil), bytes.TrimSpace(stepRaw)...),
	}, nil
}

// ValidateSessionMetaV2Line validates one JSONL session_meta line emitted by an
// ATIF-v2.0 converter (interface_version 2):
//   - line length <= MaxNormalizerLineBytes (1 MiB)
//   - closed top-level field allowlist (type, session_id, trajectory_id,
//     native_relative_path, agent, environments, is_subagent,
//     parent_session_id, stats)
//   - validates agent (and optional environments) against pkg/trajectory/atif/v2
//     Draft 2020-12 JSON Schemas and semantic invariants
//   - strips and counts any keys under agent.extensions["io.scion.trajectory"]
//     (case-insensitive namespace match; Hub/L1 stamper owns attribution)
//   - caps serialized stats object size at MaxSessionMetaStatsBytes (64 KiB)
//   - validates native_relative_path against the harness registry
//
// Returns 0 for strippedScionKeys on any error.
func ValidateSessionMetaV2Line(line []byte, harness string) (SessionMetaV2, int, error) {
	if len(line) > MaxNormalizerLineBytes {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2 line exceeds maximum size of %d bytes", MaxNormalizerLineBytes)
	}
	if harness == "" {
		return SessionMetaV2{}, 0, errors.New("harness is required")
	}

	rawObj, err := decodeJSONObjectStrict(line)
	if err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: %w", err)
	}

	for _, k := range sortedRawMapKeys(rawObj) {
		v := rawObj[k]
		if _, allowed := sessionMetaV2AllowedFields[k]; !allowed {
			return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: disallowed field %q", k)
		}
		if k == "type" {
			var typ string
			if err := json.Unmarshal(v, &typ); err != nil || typ != "session_meta" {
				return SessionMetaV2{}, 0, errors.New("session_meta_v2: invalid type field")
			}
		}
	}

	sessionID, err := parseRequiredString(rawObj, "session_id")
	if err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: %w", err)
	}
	trajectoryID, err := parseRequiredString(rawObj, "trajectory_id")
	if err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: %w", err)
	}
	relPath, err := parseRequiredString(rawObj, "native_relative_path")
	if err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: %w", err)
	}
	if err := ValidateTrajectoryRelativePath(harness, relPath); err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: %w", err)
	}

	agentRaw, ok := rawObj["agent"]
	if !ok || isJSONNull(agentRaw) {
		return SessionMetaV2{}, 0, errors.New("session_meta_v2: agent is required")
	}
	if _, err := decodeJSONObjectStrict(agentRaw); err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: agent: %w", err)
	}

	// Validate agent and optional environments via ATIF-v2.0's normative
	// Trajectory record schema and semantic rules.
	trajPayload := map[string]json.RawMessage{
		"agent": agentRaw,
	}
	if envRaw, hasEnv := rawObj["environments"]; hasEnv && !isJSONNull(envRaw) {
		trajPayload["environments"] = envRaw
	}
	trajBytes, err := json.Marshal(trajPayload)
	if err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: encode trajectory check: %w", err)
	}
	syntheticRecord, err := json.Marshal(struct {
		Type         string          `json:"type"`
		SessionID    string          `json:"session_id"`
		TrajectoryID string          `json:"trajectory_id"`
		Trajectory   json.RawMessage `json:"trajectory"`
	}{
		Type:         atifv2.RecordTypeTrajectory,
		SessionID:    sessionID,
		TrajectoryID: trajectoryID,
		Trajectory:   trajBytes,
	})
	if err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: encode record check: %w", err)
	}
	if err := atifv2.ValidateRecordJSON(syntheticRecord); err != nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: %w", err)
	}
	rec, err := atifv2.ParseRecord(syntheticRecord)
	if err != nil || rec.Trajectory == nil {
		return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: parse validated trajectory: %w", err)
	}

	agent := rec.Trajectory.Agent
	var strippedScion int
	if len(agent.Extensions) > 0 {
		for k, v := range agent.Extensions {
			if strings.EqualFold(k, atifV2ScionExtensionNamespace) {
				strippedScion += len(v)
				delete(agent.Extensions, k)
			}
		}
		if len(agent.Extensions) == 0 {
			agent.Extensions = nil
		}
	}

	var isSubagent bool
	if subRaw, has := rawObj["is_subagent"]; has && !isJSONNull(subRaw) {
		if err := json.Unmarshal(subRaw, &isSubagent); err != nil {
			return SessionMetaV2{}, 0, errors.New("session_meta_v2: is_subagent must be a boolean")
		}
	}

	var parentSessionID *string
	if pRaw, has := rawObj["parent_session_id"]; has && !isJSONNull(pRaw) {
		var p string
		if err := json.Unmarshal(pRaw, &p); err != nil {
			return SessionMetaV2{}, 0, errors.New("session_meta_v2: parent_session_id must be a string or null")
		}
		parentSessionID = &p
	}
	if !isSubagent && parentSessionID != nil {
		return SessionMetaV2{}, 0, errors.New("session_meta_v2: parent_session_id must be null when is_subagent is false")
	}
	if isSubagent && (parentSessionID == nil || *parentSessionID == "") {
		return SessionMetaV2{}, 0, errors.New("session_meta_v2: parent_session_id is required when is_subagent is true")
	}

	var stats map[string]any
	if statsRaw, has := rawObj["stats"]; has && !isJSONNull(statsRaw) {
		trimmed := bytes.TrimSpace(statsRaw)
		if len(trimmed) > MaxSessionMetaStatsBytes {
			return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: stats exceeds maximum size of %d bytes", MaxSessionMetaStatsBytes)
		}
		if _, err := decodeJSONObjectStrict(trimmed); err != nil {
			return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: stats: %w", err)
		}
		if err := json.Unmarshal(trimmed, &stats); err != nil {
			return SessionMetaV2{}, 0, fmt.Errorf("session_meta_v2: stats decode: %w", err)
		}
	}

	return SessionMetaV2{
		SessionID:          sessionID,
		TrajectoryID:       trajectoryID,
		NativeRelativePath: relPath,
		Agent:              agent,
		Environments:       rec.Trajectory.Environments,
		IsSubagent:         isSubagent,
		ParentSessionID:    parentSessionID,
		Stats:              stats,
	}, strippedScion, nil
}

// ValidTokenStatus reports whether v is one of the canonical TokenStatus* values.
func ValidTokenStatus(v string) bool {
	switch v {
	case TokenStatusReported, TokenStatusPartial, TokenStatusNotReported, TokenStatusUnverified, TokenStatusMalformed:
		return true
	default:
		return false
	}
}

// ValidateATIFStep validates a single ATIF-v1.8 step JSON object against the
// Go trust-boundary structural rules (contract §3).
//
// prevStepID is the previous accepted step_id for this session (pass 0 before
// the first step); step_id must be strictly greater than prevStepID.
func ValidateATIFStep(stepRaw []byte, prevStepID int) (ATIFStep, error) {
	if len(stepRaw) > MaxNormalizerLineBytes {
		return ATIFStep{}, fmt.Errorf("atif_step exceeds maximum size of %d bytes", MaxNormalizerLineBytes)
	}
	obj, err := decodeJSONObjectStrict(stepRaw)
	if err != nil {
		return ATIFStep{}, fmt.Errorf("atif_step: %w", err)
	}

	stepIDPtr, present, err := parseStrictInt64Field(obj, "step_id")
	if err != nil {
		return ATIFStep{}, fmt.Errorf("atif_step: %w", err)
	}
	if !present || stepIDPtr == nil {
		return ATIFStep{}, errors.New("atif_step: step_id is required")
	}
	if *stepIDPtr <= int64(prevStepID) || *stepIDPtr > math.MaxInt32 {
		return ATIFStep{}, fmt.Errorf("atif_step: step_id %d must be strictly greater than previous step_id %d", *stepIDPtr, prevStepID)
	}

	srcRaw, ok := obj["source"]
	if !ok {
		return ATIFStep{}, errors.New("atif_step: source is required")
	}
	var source string
	if err := json.Unmarshal(srcRaw, &source); err != nil {
		return ATIFStep{}, fmt.Errorf("atif_step: source must be a string: %w", err)
	}
	switch source {
	case "system", "user", "agent":
	default:
		return ATIFStep{}, fmt.Errorf("atif_step: invalid source %q (want system, user, or agent)", source)
	}

	msgRaw, ok := obj["message"]
	if !ok || isJSONNull(msgRaw) {
		return ATIFStep{}, errors.New("atif_step: message is required")
	}

	step := ATIFStep{
		StepID:  int(*stepIDPtr),
		Source:  source,
		Message: append(json.RawMessage(nil), msgRaw...),
		Raw:     append(json.RawMessage(nil), bytes.TrimSpace(stepRaw)...),
	}

	if metricsRaw, hasMetrics := obj["metrics"]; hasMetrics && !isJSONNull(metricsRaw) {
		metrics, err := validateATIFMetrics(metricsRaw, source)
		if err != nil {
			return ATIFStep{}, fmt.Errorf("atif_step: %w", err)
		}
		step.Metrics = metrics
	}

	if extraRaw, hasExtra := obj["extra"]; hasExtra && !isJSONNull(extraRaw) {
		extraObj, err := decodeJSONObjectStrict(extraRaw)
		if err != nil {
			return ATIFStep{}, fmt.Errorf("atif_step: extra: %w", err)
		}
		if err := validateATIFExtraScion(extraObj, source); err != nil {
			return ATIFStep{}, fmt.Errorf("atif_step: %w", err)
		}
		step.Extra = extraObj
	}

	return step, nil
}

func validateATIFMetrics(metricsRaw []byte, source string) (*ATIFStepMetrics, error) {
	obj, err := decodeJSONObjectStrict(metricsRaw)
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	m := &ATIFStepMetrics{}
	for _, field := range []struct {
		name string
		dst  **int64
	}{
		{"prompt_tokens", &m.PromptTokens},
		{"completion_tokens", &m.CompletionTokens},
		{"cached_tokens", &m.CachedTokens},
	} {
		val, _, err := parseStrictInt64Field(obj, field.name)
		if err != nil {
			return nil, fmt.Errorf("metrics: %w", err)
		}
		if val != nil && *val < 0 {
			return nil, fmt.Errorf("metrics: %s must be non-negative (got %d)", field.name, *val)
		}
		*field.dst = val
	}
	if costRaw, ok := obj["cost_usd"]; ok && !isJSONNull(costRaw) {
		var cost float64
		if err := json.Unmarshal(costRaw, &cost); err != nil || math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
			return nil, fmt.Errorf("metrics: cost_usd must be a non-negative finite number")
		}
		m.CostUSD = &cost
	}
	if extraRaw, ok := obj["extra"]; ok && !isJSONNull(extraRaw) {
		extraObj, err := decodeJSONObjectStrict(extraRaw)
		if err != nil {
			return nil, fmt.Errorf("metrics.extra: %w", err)
		}
		if err := validateATIFExtraScion(extraObj, source); err != nil {
			return nil, fmt.Errorf("metrics.%w", err)
		}
		m.Extra = extraObj
	}
	return m, nil
}

func validateATIFExtraScion(extraObj map[string]json.RawMessage, source string) error {
	scionRaw, ok := extraObj["scion"]
	if !ok || isJSONNull(scionRaw) {
		return nil
	}
	scionObj, err := decodeJSONObjectStrict(scionRaw)
	if err != nil {
		return fmt.Errorf("extra.scion: %w", err)
	}
	for _, k := range sortedRawMapKeys(scionObj) {
		v := scionObj[k]
		switch {
		case k == "scion_input_channel":
			if source != "user" {
				return fmt.Errorf("extra.scion.%s is only allowed on user steps (source=%q)", k, source)
			}
			if !isJSONNull(v) {
				var s string
				if err := json.Unmarshal(v, &s); err != nil {
					return fmt.Errorf("extra.scion.%s must be a string", k)
				}
			}
		case isInSet(atifExtraScionTokenKeys, k):
			val, _, err := parseStrictInt64Field(scionObj, k)
			if err != nil {
				return fmt.Errorf("extra.scion.%w", err)
			}
			if val != nil && *val < 0 {
				return fmt.Errorf("extra.scion.%s must be non-negative (got %d)", k, *val)
			}
		case k == "token_status":
			if !isJSONNull(v) {
				var ts string
				if err := json.Unmarshal(v, &ts); err != nil || !ValidTokenStatus(ts) {
					return fmt.Errorf("extra.scion.token_status has invalid value %s", string(bytes.TrimSpace(v)))
				}
			}
		case k == "input_derivation":
			if !isJSONNull(v) {
				var deriv string
				if err := json.Unmarshal(v, &deriv); err != nil || (deriv != "" && deriv != InputDerivationReported && deriv != InputDerivationDerived) {
					return fmt.Errorf("extra.scion.input_derivation has invalid value %s", string(bytes.TrimSpace(v)))
				}
			}
		case isInSet(atifExtraScionStringKeys, k):
			if !isJSONNull(v) {
				var s string
				if err := json.Unmarshal(v, &s); err != nil {
					return fmt.Errorf("extra.scion.%s must be a string", k)
				}
			}
		default:
			return fmt.Errorf("extra.scion: disallowed key %q", k)
		}
	}
	return nil
}

func isInSet(set map[string]struct{}, k string) bool {
	_, ok := set[k]
	return ok
}

func sortedRawMapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func parseRequiredString(obj map[string]json.RawMessage, name string) (string, error) {
	raw, ok := obj[name]
	if !ok || isJSONNull(raw) {
		return "", fmt.Errorf("%s is required", name)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s must be a string", name)
	}
	if s == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return s, nil
}

func parseOptionalString(obj map[string]json.RawMessage, name string) (string, error) {
	raw, ok := obj[name]
	if !ok || isJSONNull(raw) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return s, nil
}

// decodeJSONObjectStrict decodes a JSON object without trailing tokens or
// trailing garbage, and rejects duplicate keys. Trailing whitespace is allowed.
func decodeJSONObjectStrict(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}

	out := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid JSON key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string object key")
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate JSON key %q", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, fmt.Errorf("invalid JSON value for %q: %w", key, err)
		}
		out[key] = val
	}
	// Consume closing '}'.
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("unterminated JSON object: %w", err)
	}
	// Require EOF after the closing '}' (allows trailing whitespace, rejects
	// both valid trailing JSON tokens and trailing non-JSON garbage).
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing content after JSON object")
	}
	return out, nil
}

// parseStrictInt64Field extracts an integer JSON field from obj, rejecting
// floats, strings, booleans, and overflows. A JSON null returns (nil, true, nil).
func parseStrictInt64Field(obj map[string]json.RawMessage, name string) (*int64, bool, error) {
	raw, ok := obj[name]
	if !ok {
		return nil, false, nil
	}
	if isJSONNull(raw) {
		return nil, true, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var num json.Number
	if err := dec.Decode(&num); err != nil {
		return nil, true, fmt.Errorf("%s must be an integer", name)
	}
	s := num.String()
	if strings.ContainsAny(s, ".eE") {
		return nil, true, fmt.Errorf("%s must be an integer (got %s)", name, s)
	}
	v, err := num.Int64()
	if err != nil {
		return nil, true, fmt.Errorf("%s must be a valid int64: %w", name, err)
	}
	return &v, true, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
