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

package kit

import (
	"math"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

// TruncationMarker is appended to text fields shortened to fit size budgets.
const TruncationMarker = "... [truncated]"

// SortFiles returns a shallow copy of files sorted deterministically by
// NativeRelativePath ascending. Within a path, jsonl_append artifacts precede
// whole-file snapshot/export artifacts (ensuring a strict weak ordering even
// if kinds are ever mixed on one path); whole-file snapshot/export artifacts
// are ordered newest-first (descending Generation) so converters try the latest
// generation first and fall back to earlier generations only on integrity
// failure, while jsonl_append artifacts are ordered ascending by Generation.
func SortFiles(files []convert.File) []convert.File {
	out := make([]convert.File, len(files))
	copy(out, files)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].NativeRelativePath != out[j].NativeRelativePath {
			return out[i].NativeRelativePath < out[j].NativeRelativePath
		}
		wi := isWholeFileKind(out[i].Kind)
		wj := isWholeFileKind(out[j].Kind)
		if wi != wj {
			return !wi
		}
		if wi {
			return out[i].Generation > out[j].Generation
		}
		return out[i].Generation < out[j].Generation
	})
	return out
}

func isWholeFileKind(kind string) bool {
	return kind == telemetrycontract.TrajectoryArtifactKindSnapshot ||
		kind == telemetrycontract.TrajectoryArtifactKindExport
}

// NormalizeTimestampStrict returns a canonical UTC RFC3339Nano timestamp only
// when ts parses cleanly as RFC3339/RFC3339Nano with year >= 1; otherwise "".
// Converters must never fabricate synthetic timestamps (such as Unix epoch or
// time.Now()) when a native timestamp is absent or malformed.
func NormalizeTimestampStrict(ts string) string {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil || t.Year() < 1 {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// TruncateText truncates s to at most maxBytes on a UTF-8 rune boundary,
// appending TruncationMarker when truncated.
func TruncateText(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	keep := maxBytes - len(TruncationMarker)
	if keep < 0 {
		keep = 0
	}
	// Avoid splitting a multi-byte UTF-8 rune at the cut boundary.
	for keep > 0 && (s[keep]&0xC0) == 0x80 {
		keep--
	}
	return s[:keep] + TruncationMarker, true
}

// TruncateRunes truncates s to at most maxRunes Unicode code points.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

// NonNegPtr returns a copy of *p when p != nil and *p >= 0, or nil otherwise.
func NonNegPtr(p *int64) *int64 {
	if p == nil || *p < 0 {
		return nil
	}
	v := *p
	return &v
}

// MaxInt64Ptr returns a pointer to the larger of a and b, handling nil inputs.
func MaxInt64Ptr(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	if a == nil {
		v := *b
		return &v
	}
	if b == nil {
		v := *a
		return &v
	}
	if *b > *a {
		v := *b
		return &v
	}
	v := *a
	return &v
}

// PtrVal dereferences p or returns 0 when p is nil.
func PtrVal(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// OptStrPtr returns nil for "" or a pointer to a copy of s otherwise.
func OptStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// FirstNonEmpty returns the first non-empty string in vals, or "".
func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// EnsureExtraMap returns m if non-nil, or allocates a new empty map.
func EnsureExtraMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// ResolveModel returns (model, "event") when model is non-empty, or
// ("unknown", "unknown") when absent, matching Track 1 semantics.
func ResolveModel(model string) (string, string) {
	if model != "" {
		return model, telemetrycontract.ModelSourceEvent
	}
	return "unknown", telemetrycontract.ModelSourceUnknown
}

// ApplyCostUSD converts a non-negative finite USD cost into integer micros on
// rec with currency "USD" and source "provider".
func ApplyCostUSD(rec *telemetrycontract.UsageRecordInput, costUSD *float64) {
	if rec == nil || costUSD == nil || math.IsNaN(*costUSD) || math.IsInf(*costUSD, 0) || *costUSD < 0 {
		return
	}
	micros := int64(math.Round(*costUSD * 1e6))
	rec.ReportedCostMicros = &micros
	rec.ReportedCostCurrency = "USD"
	rec.ReportedCostSource = "provider"
}

// MergeUsageRecord merges a streaming chunk usage record into dst by
// per-channel max while preferring non-empty metadata and propagating error
// status.
func MergeUsageRecord(dst, next *telemetrycontract.UsageRecordInput) {
	dst.Input = MaxInt64Ptr(dst.Input, next.Input)
	dst.Output = MaxInt64Ptr(dst.Output, next.Output)
	dst.CacheRead = MaxInt64Ptr(dst.CacheRead, next.CacheRead)
	dst.CacheWrite = MaxInt64Ptr(dst.CacheWrite, next.CacheWrite)
	dst.CacheWrite1h = MaxInt64Ptr(dst.CacheWrite1h, next.CacheWrite1h)
	dst.Reasoning = MaxInt64Ptr(dst.Reasoning, next.Reasoning)
	dst.ReportedCostMicros = MaxInt64Ptr(dst.ReportedCostMicros, next.ReportedCostMicros)
	if dst.ReportedCostMicros != nil && dst.ReportedCostCurrency == "" {
		dst.ReportedCostCurrency = next.ReportedCostCurrency
		dst.ReportedCostSource = next.ReportedCostSource
	}
	if dst.Model == "" && next.Model != "" {
		dst.Model = next.Model
		dst.ModelSource = next.ModelSource
	}
	if next.ServiceTier != "" && (dst.ServiceTier == "" || (dst.ServiceTier == "standard" && next.ServiceTier != "standard")) {
		dst.ServiceTier = next.ServiceTier
	}
	if dst.NativeRequestIDRaw == "" && next.NativeRequestIDRaw != "" {
		dst.NativeRequestIDRaw = next.NativeRequestIDRaw
	}
	if next.Status == telemetrycontract.UsageRecordStatusError {
		dst.Status = telemetrycontract.UsageRecordStatusError
	}
}

// IsTestedHarnessVersion reports whether ver matches any glob in patterns. An
// empty version returns true (no mismatch override triggered).
func IsTestedHarnessVersion(ver string, patterns []string) bool {
	if ver == "" {
		return true
	}
	for _, pat := range patterns {
		if ok, err := path.Match(pat, ver); err == nil && ok {
			return true
		}
	}
	return false
}
