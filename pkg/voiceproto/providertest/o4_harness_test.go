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

package providertest

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestO4Harness_GeminiAndOpenAI_NoTranscriptLeakAndZeroUnintendedSends(t *testing.T) {
	corpus := DefaultO4Corpus()
	providers := []string{"gemini", "openai"}
	deadlines := []time.Duration{
		0,
		250 * time.Millisecond,
		500 * time.Millisecond,
		1000 * time.Millisecond,
		1500 * time.Millisecond,
		2500 * time.Millisecond,
	}

	report := RunO4Harness(providers, deadlines, corpus)
	if len(report.Summaries) != len(providers)*len(deadlines) {
		t.Fatalf("summaries = %d, want %d", len(report.Summaries), len(providers)*len(deadlines))
	}

	rawJSON, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("json.Marshal(report): %v", err)
	}
	jsonText := strings.ToLower(string(rawJSON))

	// Strict privacy invariant (design §6.5): NO transcript text may appear
	// anywhere in the O4 harness output.
	for _, c := range corpus {
		for _, secret := range []string{c.Transcript, c.PartialTranscript} {
			s := strings.ToLower(strings.TrimSpace(secret))
			if s == "" {
				continue
			}
			if strings.Contains(jsonText, s) {
				t.Fatalf("O4 report leaked synthetic transcript text %q into output", secret)
			}
		}
	}

	for _, sum := range report.Summaries {
		if sum.UnintendedSendCount != 0 {
			t.Fatalf("provider=%s deadline=%dms unintended_send_count=%d, must be 0",
				sum.Provider, sum.DeadlineMS, sum.UnintendedSendCount)
		}
		if sum.NegativeControlCases == 0 {
			t.Fatalf("provider=%s deadline=%dms expected negative_control_cases > 0", sum.Provider, sum.DeadlineMS)
		}
		if sum.ClearClarificationRate <= 0 {
			t.Fatalf("provider=%s deadline=%dms expected clear_clarification_rate > 0 for partial/conflicting clear cases", sum.Provider, sum.DeadlineMS)
		}
		if sum.ReasonCounts[O4ReasonPartialOnly] == 0 {
			t.Fatalf("provider=%s deadline=%dms missing partial_only reason category", sum.Provider, sum.DeadlineMS)
		}
		t.Logf("O4 provider=%-6s deadline=%4dms auto_send=%.2f draft=%.2f clarify=%.2f blocked=%.2f neg_ctrl=%d unintended=%d p50=%.0fms p95=%.0fms p99=%.0fms",
			sum.Provider, sum.DeadlineMS,
			sum.ClearAutoSendRate, sum.ClearDraftRate, sum.ClearClarificationRate, sum.ClearBlockedRate,
			sum.NegativeControlCases, sum.UnintendedSendCount,
			sum.LatencyP50MS, sum.LatencyP95MS, sum.LatencyP99MS)
	}

	// Verify monotonic improvement in clear_auto_send_rate as deadline grows
	// from 0ms to 2500ms for each provider.
	byKey := make(map[string]O4ProviderDeadlineSummary)
	for _, s := range report.Summaries {
		byKey[s.Provider+"_"+time.Duration(s.DeadlineMS*int64(time.Millisecond)).String()] = s
	}
	for _, p := range providers {
		s0 := byKey[p+"_0s"]
		s1500 := byKey[p+"_1.5s"]
		s2500 := byKey[p+"_2.5s"]
		if !(s0.ClearAutoSendRate < s1500.ClearAutoSendRate && s1500.ClearAutoSendRate < s2500.ClearAutoSendRate) {
			t.Fatalf("provider=%s expected clear_auto_send_rate to increase with deadline: 0ms=%.4f 1500ms=%.4f 2500ms=%.4f",
				p, s0.ClearAutoSendRate, s1500.ClearAutoSendRate, s2500.ClearAutoSendRate)
		}
	}
}
