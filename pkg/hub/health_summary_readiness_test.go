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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadinessStreakAttention_ItemsAndOverflow(t *testing.T) {
	sec := &HealthSummaryReadinessStreaks{
		Threshold: HealthReadinessStreakThreshold,
		Items: []HealthReadinessStreak{
			{
				AgentID:        "a1",
				AgentName:      "repo-maintenance",
				AgentSlug:      "repo-maintenance",
				ProjectID:      "p1",
				ProjectSlug:    "ops",
				Consecutive:    25,
				LastReason:     tmuxdeliver.ReadyReasonPaneUnmatched,
				LastReasonHint: readyReasonHints[tmuxdeliver.ReadyReasonPaneUnmatched],
				Remedy:         healthReadinessRemedy(tmuxdeliver.ReadyReasonPaneUnmatched, "repo-maintenance", "repo-maintenance", "a1"),
			},
			{
				AgentID:     "a2",
				AgentName:   "worker-2",
				AgentSlug:   "worker-2",
				ProjectID:   "p2",
				Consecutive: 3,
				LastReason:  "custom_harness_code",
				Remedy:      healthReadinessRemedy("custom_harness_code", "worker-2", "worker-2", "a2"),
			},
			{
				AgentID:     "a3",
				AgentName:   "worker-3",
				AgentSlug:   "worker-3",
				ProjectID:   "p2",
				Consecutive: 4,
				Remedy:      healthReadinessRemedy("", "worker-3", "worker-3", "a3"),
			},
		},
		Total: 5,
	}

	got := readinessStreakAttention(sec)
	require.Len(t, got, 4)

	assert.Equal(t, HealthAttentionWarning, got[0].Severity)
	assert.Equal(t, HealthAttentionAgentReadiness, got[0].Kind)
	assert.Equal(t, HealthAttentionSubject{Type: HealthSubjectAgent, ID: "a1", Name: "repo-maintenance", ProjectID: "p1"}, got[0].Subject)
	assert.Contains(t, got[0].Message, "Agent ops / repo-maintenance has 25 consecutive not_ready delivery failures")
	assert.Contains(t, got[0].Message, "harness pane did not match ready prompt [pane_unmatched]")
	assert.Contains(t, got[0].Message, "scion look repo-maintenance")

	assert.Contains(t, got[1].Message, "Agent worker-2 has 3 consecutive not_ready delivery failures (last reason: [custom_harness_code])")
	assert.Contains(t, got[1].Message, "scion look worker-2")

	assert.Contains(t, got[2].Message, "Agent worker-3 has 4 consecutive not_ready delivery failures.")
	assert.NotContains(t, got[2].Message, "last reason")

	assert.Equal(t, HealthAttentionItem{
		Severity: HealthAttentionWarning,
		Kind:     HealthAttentionAgentReadiness,
		Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
		Message:  "2 more agents have repeated not_ready delivery failures",
	}, got[3])
}

func TestReadinessStreakAttention_NilEmptyAndScanLimited(t *testing.T) {
	assert.Equal(t, []HealthAttentionItem{{
		Severity: HealthAttentionWarning,
		Kind:     HealthAttentionAgentReadiness,
		Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
		Message:  "Agent readiness streak data not available",
	}}, readinessStreakAttention(nil))

	assert.Empty(t, readinessStreakAttention(&HealthSummaryReadinessStreaks{
		Threshold: HealthReadinessStreakThreshold,
		Items:     []HealthReadinessStreak{},
	}))

	// ScanLimited with overflow.
	withMore := readinessStreakAttention(&HealthSummaryReadinessStreaks{
		Threshold:   HealthReadinessStreakThreshold,
		Items:       []HealthReadinessStreak{{AgentID: "a1", AgentName: "a1", Consecutive: 3}},
		Total:       2,
		Truncated:   true,
		ScanLimited: true,
	})
	require.Len(t, withMore, 2)
	assert.Equal(t, "At least 1 more agent has repeated not_ready delivery failures", withMore[1].Message)

	// ScanLimited with no visible overflow.
	scanOnly := readinessStreakAttention(&HealthSummaryReadinessStreaks{
		Threshold:   HealthReadinessStreakThreshold,
		Items:       []HealthReadinessStreak{},
		Total:       0,
		Truncated:   true,
		ScanLimited: true,
	})
	require.Len(t, scanOnly, 1)
	assert.Equal(t, "More agents may have repeated not_ready delivery failures", scanOnly[0].Message)
}

func TestDeriveHealthSummaryStatus_ReadinessStreaksDoNotDegradeStatus(t *testing.T) {
	r := healthyPolicyResp()
	r.ReadinessStreaks = &HealthSummaryReadinessStreaks{
		Threshold: HealthReadinessStreakThreshold,
		Items: []HealthReadinessStreak{{
			AgentID:        "a1",
			AgentName:      "stuck-agent",
			AgentSlug:      "stuck-agent",
			ProjectID:      "p1",
			ProjectSlug:    "ops",
			Consecutive:    5,
			LastReason:     "composer_extra_lines",
			LastReasonHint: readyReasonHints["composer_extra_lines"],
			Remedy:         healthReadinessRemedy("composer_extra_lines", "stuck-agent", "stuck-agent", "a1"),
		}},
		Total: 1,
	}

	status, items := deriveHealthSummaryStatus(r)
	assert.Equal(t, HealthStatusHealthy, status, "caller-scoped readiness streaks must not alter overall status")
	require.Len(t, items, 1)
	assert.Equal(t, HealthAttentionAgentReadiness, items[0].Kind)
	assert.Equal(t, HealthAttentionWarning, items[0].Severity)
}

func TestHealthReadinessRemedy_SanitizesTarget(t *testing.T) {
	hostile := "agent\x1b[31m-1\u009b31m\x07\u202e\nline2\rline3"
	cases := []struct {
		name         string
		slug, agName string
		id           string
	}{
		{name: "hostile slug", slug: hostile, agName: "clean-name", id: "clean-id"},
		{name: "hostile name fallback", slug: "", agName: hostile, id: "clean-id"},
		{name: "hostile id fallback", slug: "", agName: "", id: hostile},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := healthReadinessRemedy(tmuxdeliver.ReadyReasonPaneUnmatched, tc.slug, tc.agName, tc.id)
			assert.Contains(t, got, "scion look ")
			assert.NotContains(t, got, "\x1b")
			assert.NotContains(t, got, "\u009b")
			assert.NotContains(t, got, "\x9b")
			assert.NotContains(t, got, "\x07")
			assert.NotContains(t, got, "\u202e")
			assert.False(t, strings.ContainsAny(got, "\n\r"), "remedy must stay single-line: %q", got)
		})
	}

	t.Run("control-only target falls back to generic remedy", func(t *testing.T) {
		got := healthReadinessRemedy("", "\x1b\x07\u202e\n\r", "", "")
		assert.Equal(t, "Inspect the agent's pane or restart the agent", got)
	})
}
