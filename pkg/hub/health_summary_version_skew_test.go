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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentVersionSkewAttention_ItemsAndOverflow(t *testing.T) {
	sec := &HealthSummaryAgentVersionSkew{
		Items: []HealthAgentVersionSkew{
			{
				AgentID:          "a1",
				AgentName:        "Worker One",
				AgentSlug:        "worker-1",
				ProjectID:        "p1",
				ProjectSlug:      "ops",
				ExpectedVersion:  "v0.12.0",
				ExpectedSource:   versionskew.ExpectedSourceHub,
				ImageVersion:     "v0.11.0",
				SciontoolVersion: "v0.12.0",
				MismatchedFields: []string{versionskew.MismatchFieldImageVersion},
			},
			{
				AgentID:          "a2",
				AgentName:        "worker-2",
				AgentSlug:        "worker-2",
				ProjectID:        "p2",
				ExpectedVersion:  "1e823035",
				ExpectedSource:   versionskew.ExpectedSourceBroker,
				ImageRevision:    "deadbeef0123456789abcdef0123456789abcdef",
				SciontoolVersion: "cafe1234",
				MismatchedFields: []string{versionskew.MismatchFieldImageRevision, versionskew.MismatchFieldSciontoolVersion},
			},
		},
		Total:     5,
		Truncated: true,
	}

	got := agentVersionSkewAttention(sec)
	require.Len(t, got, 3)

	assert.Equal(t, HealthAttentionWarning, got[0].Severity)
	assert.Equal(t, HealthAttentionAgentImageSkew, got[0].Kind)
	assert.Equal(t, HealthAttentionSubject{Type: HealthSubjectAgent, ID: "a1", Name: "Worker One", ProjectID: "p1"}, got[0].Subject)
	assert.Equal(t, "Agent ops / worker-1 runs image v0.11.0 (expected hub v0.12.0)", got[0].Message)

	assert.Equal(t, HealthAttentionWarning, got[1].Severity)
	assert.Equal(t, HealthAttentionAgentImageSkew, got[1].Kind)
	assert.Equal(t, "Agent worker-2 runs image revision deadbeef, sciontool cafe1234 (expected broker 1e823035)", got[1].Message)

	assert.Equal(t, HealthAttentionItem{
		Severity: HealthAttentionWarning,
		Kind:     HealthAttentionAgentImageSkew,
		Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
		Message:  "3 more agents have an image or sciontool version mismatch",
	}, got[2])
}

func TestAgentVersionSkewAttention_NilUnavailableAndScanLimited(t *testing.T) {
	// Nil means experiment disabled: emit no attention items.
	assert.Nil(t, agentVersionSkewAttention(nil))

	// Unavailable when enabled and store failed: emit one warning item.
	assert.Equal(t, []HealthAttentionItem{{
		Severity: HealthAttentionWarning,
		Kind:     HealthAttentionAgentImageSkew,
		Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
		Message:  "Agent version skew data not available",
	}}, agentVersionSkewAttention(&HealthSummaryAgentVersionSkew{Unavailable: true}))

	// Empty items, not scan limited: no attention items.
	assert.Empty(t, agentVersionSkewAttention(&HealthSummaryAgentVersionSkew{
		Items: []HealthAgentVersionSkew{},
	}))

	// ScanLimited with overflow.
	withMore := agentVersionSkewAttention(&HealthSummaryAgentVersionSkew{
		Items:       []HealthAgentVersionSkew{},
		Total:       2,
		Truncated:   true,
		ScanLimited: true,
	})
	require.Len(t, withMore, 1)
	assert.Equal(t, "At least 2 more agents have an image or sciontool version mismatch", withMore[0].Message)

	// ScanLimited without overflow.
	scanOnly := agentVersionSkewAttention(&HealthSummaryAgentVersionSkew{
		Items:       []HealthAgentVersionSkew{},
		Total:       0,
		Truncated:   true,
		ScanLimited: true,
	})
	require.Len(t, scanOnly, 1)
	assert.Equal(t, "More agents may have an image or sciontool version mismatch", scanOnly[0].Message)
}

func TestDeriveHealthSummaryStatus_AgentVersionSkewDoesNotDegradeStatus(t *testing.T) {
	r := healthySummaryResponse()
	r.AgentVersionSkew = &HealthSummaryAgentVersionSkew{
		Items: []HealthAgentVersionSkew{
			{
				AgentID:          "a1",
				AgentName:        "worker-1",
				AgentSlug:        "worker-1",
				ProjectID:        "p1",
				ProjectSlug:      "ops",
				ExpectedVersion:  "v0.12.0",
				ExpectedSource:   versionskew.ExpectedSourceHub,
				ImageVersion:     "v0.11.0",
				MismatchedFields: []string{versionskew.MismatchFieldImageVersion},
			},
		},
		Total: 1,
	}

	status, items := deriveHealthSummaryStatus(r)
	assert.Equal(t, HealthStatusHealthy, status, "agent_image_version_mismatch must remain warning-only and never degrade overall health status")
	require.Len(t, items, 1)
	assert.Equal(t, HealthAttentionWarning, items[0].Severity)
	assert.Equal(t, HealthAttentionAgentImageSkew, items[0].Kind)
}
