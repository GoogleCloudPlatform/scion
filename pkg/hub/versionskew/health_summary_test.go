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

package versionskew

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompareReportedRuntime(t *testing.T) {
	tests := []struct {
		name     string
		expected string
		reported *api.AgentReportedRuntime
		want     []string
	}{
		{
			name:     "nil reported runtime treated as unknown",
			expected: "v0.12.0",
			reported: nil,
			want:     nil,
		},
		{
			name:     "empty reported fields treated as unknown",
			expected: "v0.12.0",
			reported: &api.AgentReportedRuntime{},
			want:     nil,
		},
		{
			name:     "dev and unknown placeholders ignored",
			expected: "v0.12.0",
			reported: &api.AgentReportedRuntime{
				ImageVersion:     "dev",
				ImageRevision:    "unknown",
				SciontoolVersion: "DEV",
			},
			want: nil,
		},
		{
			name:     "empty or unknown expected version produces no mismatch",
			expected: "unknown",
			reported: &api.AgentReportedRuntime{
				ImageVersion:     "v0.11.0",
				SciontoolVersion: "v0.11.0",
			},
			want: nil,
		},
		{
			name:     "release build match ignores commit revision",
			expected: "v0.12.0",
			reported: &api.AgentReportedRuntime{
				ImageVersion:     "v0.12.0",
				ImageRevision:    "1e823035deadbeef0123456789abcdef01234567",
				SciontoolVersion: "v0.12.0",
			},
			want: nil,
		},
		{
			name:     "release build imageVersion mismatch",
			expected: "v0.12.1",
			reported: &api.AgentReportedRuntime{
				ImageVersion:     "v0.12.0",
				ImageRevision:    "1e823035",
				SciontoolVersion: "v0.12.1",
			},
			want: []string{MismatchFieldImageVersion},
		},
		{
			name:     "commit-stamped build match with full 40-char revision",
			expected: "1e823035",
			reported: &api.AgentReportedRuntime{
				ImageRevision:    "1e823035deadbeef0123456789abcdef01234567",
				SciontoolVersion: "1e823035",
			},
			want: nil,
		},
		{
			name:     "commit-stamped build imageRevision mismatch",
			expected: "1e823035",
			reported: &api.AgentReportedRuntime{
				ImageRevision:    "deadbeef0123456789abcdef0123456789abcdef",
				SciontoolVersion: "1e823035",
			},
			want: []string{MismatchFieldImageRevision},
		},
		{
			name:     "sciontoolVersion mismatch only (host-mounted binary skew)",
			expected: "v0.12.0",
			reported: &api.AgentReportedRuntime{
				ImageVersion:     "v0.12.0",
				SciontoolVersion: "v0.11.9",
			},
			want: []string{MismatchFieldSciontoolVersion},
		},
		{
			name:     "both imageVersion and sciontoolVersion mismatch",
			expected: "v0.12.0",
			reported: &api.AgentReportedRuntime{
				ImageVersion:     "v0.11.0",
				SciontoolVersion: "v0.11.5",
			},
			want: []string{MismatchFieldImageVersion, MismatchFieldSciontoolVersion},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CompareReportedRuntime(tc.expected, tc.reported))
		})
	}
}

func TestResolveExpectedVersion(t *testing.T) {
	brokers := map[string]string{"broker-1": "v0.12.0", "broker-2": "dev"}

	ver, src := ResolveExpectedVersion("v0.13.0", brokers, "broker-1")
	assert.Equal(t, "v0.13.0", ver)
	assert.Equal(t, ExpectedSourceHub, src)

	ver, src = ResolveExpectedVersion("mixed", brokers, "broker-1")
	assert.Equal(t, "v0.12.0", ver)
	assert.Equal(t, ExpectedSourceBroker, src)

	ver, src = ResolveExpectedVersion("", brokers, "broker-1")
	assert.Equal(t, "v0.12.0", ver)
	assert.Equal(t, ExpectedSourceBroker, src)

	ver, src = ResolveExpectedVersion("mixed", brokers, "broker-2")
	assert.Empty(t, ver)
	assert.Empty(t, src)
}

func TestBuildHealthSummary_FilteringCapAndCallerScope(t *testing.T) {
	now := time.Now().UTC()
	agents := []store.Agent{
		{
			ID:        "a-match",
			Name:      "match",
			Slug:      "match",
			ProjectID: "p1",
			Phase:     string(state.PhaseRunning),
			ReportedRuntime: &api.AgentReportedRuntime{
				ImageVersion:     "v0.12.0",
				SciontoolVersion: "v0.12.0",
			},
		},
		{
			ID:        "a-old-image",
			Name:      "old-image",
			Slug:      "old-image",
			ProjectID: "p1",
			Phase:     string(state.PhaseRunning),
			// Older image that did not report runtime provenance.
		},
		{
			ID:        "a-stopped",
			Name:      "stopped",
			Slug:      "stopped",
			ProjectID: "p1",
			Phase:     string(state.PhaseStopped),
			ReportedRuntime: &api.AgentReportedRuntime{
				ImageVersion: "v0.10.0",
			},
		},
		{
			ID:        "a-deleted",
			Name:      "deleted",
			Slug:      "deleted",
			ProjectID: "p1",
			Phase:     string(state.PhaseRunning),
			DeletedAt: now,
			ReportedRuntime: &api.AgentReportedRuntime{
				ImageVersion: "v0.10.0",
			},
		},
		{
			ID:        "a-hidden",
			Name:      "hidden",
			Slug:      "hidden",
			ProjectID: "p-secret",
			Phase:     string(state.PhaseRunning),
			ReportedRuntime: &api.AgentReportedRuntime{
				ImageVersion: "v0.10.0",
			},
		},
		{
			ID:              "a-skew-1",
			Name:            "worker-1",
			Slug:            "worker-1",
			ProjectID:       "p1",
			RuntimeBrokerID: "b1",
			Phase:           string(state.PhaseRunning),
			ReportedRuntime: &api.AgentReportedRuntime{
				ImageVersion:     "v0.11.0",
				SciontoolVersion: "v0.12.0",
			},
		},
		{
			ID:              "a-skew-2",
			Name:            "worker-2",
			Slug:            "worker-2",
			ProjectID:       "p2",
			RuntimeBrokerID: "b1",
			Phase:           string(state.PhaseRunning),
			ReportedRuntime: &api.AgentReportedRuntime{
				ImageVersion:     "v0.12.0",
				SciontoolVersion: "v0.11.5",
			},
		},
	}

	sec, err := BuildHealthSummary(context.Background(), HealthSummaryInput{
		HubVersion: "v0.12.0",
		ListRunningAgents: func(_ context.Context, _ store.ListOptions) (*store.ListResult[store.Agent], error) {
			return &store.ListResult[store.Agent]{Items: agents}, nil
		},
		FilterReadable: func(_ context.Context, in []store.Agent) ([]store.Agent, error) {
			var out []store.Agent
			for _, ag := range in {
				if ag.ProjectID != "p-secret" {
					out = append(out, ag)
				}
			}
			return out, nil
		},
		ResolveProjectSlugs: func(_ context.Context, ids []string) map[string]string {
			return map[string]string{"p1": "alpha", "p2": "beta"}
		},
	})
	require.NoError(t, err)
	require.NotNil(t, sec)
	assert.Equal(t, 2, sec.Total)
	assert.False(t, sec.Truncated)
	assert.False(t, sec.ScanLimited)
	require.Len(t, sec.Items, 2)

	assert.Equal(t, "a-skew-1", sec.Items[0].AgentID)
	assert.Equal(t, "alpha", sec.Items[0].ProjectSlug)
	assert.Equal(t, "v0.12.0", sec.Items[0].ExpectedVersion)
	assert.Equal(t, ExpectedSourceHub, sec.Items[0].ExpectedSource)
	assert.Equal(t, []string{MismatchFieldImageVersion}, sec.Items[0].MismatchedFields)

	assert.Equal(t, "a-skew-2", sec.Items[1].AgentID)
	assert.Equal(t, "beta", sec.Items[1].ProjectSlug)
	assert.Equal(t, []string{MismatchFieldSciontoolVersion}, sec.Items[1].MismatchedFields)
}

func TestBuildHealthSummary_CapAt50AndScanLimit(t *testing.T) {
	makeAgents := func(n int) []store.Agent {
		out := make([]store.Agent, n)
		for i := 0; i < n; i++ {
			out[i] = store.Agent{
				ID:        fmt.Sprintf("ag-%03d", i),
				Name:      fmt.Sprintf("worker-%03d", i),
				Slug:      fmt.Sprintf("worker-%03d", i),
				ProjectID: "p1",
				Phase:     string(state.PhaseRunning),
				ReportedRuntime: &api.AgentReportedRuntime{
					ImageVersion: "v0.11.0",
				},
			}
		}
		return out
	}

	t.Run("default 50-item cap sets truncated", func(t *testing.T) {
		all := makeAgents(55)
		sec, err := BuildHealthSummary(context.Background(), HealthSummaryInput{
			HubVersion: "v0.12.0",
			ListRunningAgents: func(_ context.Context, _ store.ListOptions) (*store.ListResult[store.Agent], error) {
				return &store.ListResult[store.Agent]{Items: all}, nil
			},
			FilterReadable: func(_ context.Context, in []store.Agent) ([]store.Agent, error) {
				return in, nil
			},
		})
		require.NoError(t, err)
		assert.Equal(t, 55, sec.Total)
		assert.Len(t, sec.Items, DefaultHealthSummaryLimit)
		assert.True(t, sec.Truncated)
		assert.False(t, sec.ScanLimited)
	})

	t.Run("scan limit sets scan_limited and truncated", func(t *testing.T) {
		all := makeAgents(10)
		sec, err := BuildHealthSummary(context.Background(), HealthSummaryInput{
			HubVersion: "v0.12.0",
			ScanLimit:  4,
			PageSize:   3,
			ListRunningAgents: func(_ context.Context, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
				if opts.Cursor == "" {
					return &store.ListResult[store.Agent]{Items: all[:3], NextCursor: "c2"}, nil
				}
				return &store.ListResult[store.Agent]{Items: all[3:6], NextCursor: "c3"}, nil
			},
			FilterReadable: func(_ context.Context, in []store.Agent) ([]store.Agent, error) {
				return in, nil
			},
		})
		require.NoError(t, err)
		assert.Equal(t, 4, sec.Total)
		assert.Len(t, sec.Items, 4)
		assert.True(t, sec.ScanLimited)
		assert.True(t, sec.Truncated)
	})

	t.Run("list error propagates", func(t *testing.T) {
		_, err := BuildHealthSummary(context.Background(), HealthSummaryInput{
			HubVersion: "v0.12.0",
			ListRunningAgents: func(_ context.Context, _ store.ListOptions) (*store.ListResult[store.Agent], error) {
				return nil, errors.New("db down")
			},
			FilterReadable: func(_ context.Context, in []store.Agent) ([]store.Agent, error) {
				return in, nil
			},
		})
		require.Error(t, err)
	})
}
