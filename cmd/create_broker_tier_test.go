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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrintAutoResolvedBroker_Tiers(t *testing.T) {
	prevFormat := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prevFormat })

	agent := &hubclient.Agent{
		ID:                "agent-1",
		Slug:              "my-agent",
		RuntimeBrokerID:   "broker-id-1",
		RuntimeBrokerName: "broker-alpha",
	}

	tests := []struct {
		name         string
		flagBrokerID string
		reqBrokerID  string
		resp         *hubclient.CreateAgentResponse
		want         string
	}{
		{
			name: "project default tier",
			resp: &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: api.BrokerSelectionTierProjectDefault,
			},
			want: "Using project default broker broker-alpha\n",
		},
		{
			name: "hub default tier",
			resp: &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: api.BrokerSelectionTierHubDefault,
			},
			want: "Using hub default broker broker-alpha\n",
		},
		{
			name: "auto tier",
			resp: &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: api.BrokerSelectionTierAuto,
			},
			want: "Auto-selected broker broker-alpha\n",
		},
		{
			name: "explicit tier is silent",
			resp: &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: api.BrokerSelectionTierExplicit,
			},
			want: "",
		},
		{
			name: "empty tier falls back to legacy message",
			resp: &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: "",
			},
			want: "Using default broker broker-alpha\n",
		},
		{
			name: "falls back to broker ID when broker name is empty",
			resp: &hubclient.CreateAgentResponse{
				Agent: &hubclient.Agent{
					ID:              "agent-1",
					RuntimeBrokerID: "broker-id-1",
				},
				BrokerSelectionTier: api.BrokerSelectionTierHubDefault,
			},
			want: "Using hub default broker broker-id-1\n",
		},
		{
			name:         "skipped when flagBrokerID is set",
			flagBrokerID: "broker-id-1",
			resp: &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: api.BrokerSelectionTierHubDefault,
			},
			want: "",
		},
		{
			name:        "skipped when reqBrokerID is set",
			reqBrokerID: "broker-id-1",
			resp: &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: api.BrokerSelectionTierAuto,
			},
			want: "",
		},
		{
			name: "nil response is silent",
			resp: nil,
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr := captureStdoutStderr(t, func() {
				printAutoResolvedBroker(context.Background(), nil, tc.flagBrokerID, tc.reqBrokerID, tc.resp)
			})
			assert.Empty(t, stdout)
			assert.Equal(t, tc.want, stderr)
		})
	}
}

func TestWriteHubCreateText_BrokerSelectionTier(t *testing.T) {
	agent := &hubclient.Agent{
		Slug:              "my-agent",
		Phase:             "created",
		RuntimeBrokerID:   "broker-1",
		RuntimeBrokerName: "broker-alpha",
	}

	tests := []struct {
		name     string
		tier     string
		warnings []string
		wantLine string
	}{
		{
			name:     "project default",
			tier:     api.BrokerSelectionTierProjectDefault,
			wantLine: "Agent 'my-agent' created via Hub on broker broker-alpha (project default).",
		},
		{
			name:     "hub default",
			tier:     api.BrokerSelectionTierHubDefault,
			wantLine: "Agent 'my-agent' created via Hub on broker broker-alpha (hub default).",
		},
		{
			name: "auto-selected with fallthrough warning",
			tier: api.BrokerSelectionTierAuto,
			warnings: []string{
				"Hub default runtime broker does not serve this project (or is unavailable); fell back to automatic selection.",
			},
			wantLine: "Agent 'my-agent' created via Hub on broker broker-alpha (auto-selected).",
		},
		{
			name:     "explicit",
			tier:     api.BrokerSelectionTierExplicit,
			wantLine: "Agent 'my-agent' created via Hub on broker broker-alpha (explicit).",
		},
		{
			name:     "empty tier omits parenthetical",
			tier:     "",
			wantLine: "Agent 'my-agent' created via Hub on broker broker-alpha.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			writeHubCreateText(&buf, "my-agent", &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: tc.tier,
				Warnings:            tc.warnings,
			}, "", "")
			out := buf.String()
			assert.Contains(t, out, tc.wantLine+"\n")
			for _, w := range tc.warnings {
				assert.Contains(t, out, "Warning: "+w+"\n")
			}
		})
	}
}

func TestHubCreateResult_BrokerSelectionTierJSON(t *testing.T) {
	agent := &hubclient.Agent{
		Slug:              "my-agent",
		Phase:             "created",
		RuntimeBrokerID:   "broker-1",
		RuntimeBrokerName: "broker-alpha",
	}

	for _, tier := range []string{
		api.BrokerSelectionTierExplicit,
		api.BrokerSelectionTierProjectDefault,
		api.BrokerSelectionTierHubDefault,
		api.BrokerSelectionTierAuto,
	} {
		t.Run(tier, func(t *testing.T) {
			res := hubCreateResult("my-agent", &hubclient.CreateAgentResponse{
				Agent:               agent,
				BrokerSelectionTier: tier,
				Warnings:            []string{"hub default fell back"},
			}, "")
			assert.Equal(t, tier, res.Details["brokerSelectionTier"])
			assert.Equal(t, []string{"hub default fell back"}, res.Warnings)

			raw, err := json.Marshal(res)
			require.NoError(t, err)
			var decoded map[string]interface{}
			require.NoError(t, json.Unmarshal(raw, &decoded))
			details, ok := decoded["details"].(map[string]interface{})
			require.True(t, ok)
			assert.Equal(t, tier, details["brokerSelectionTier"])
		})
	}

	t.Run("empty tier omitted from details", func(t *testing.T) {
		res := hubCreateResult("my-agent", &hubclient.CreateAgentResponse{
			Agent: agent,
		}, "")
		_, exists := res.Details["brokerSelectionTier"]
		assert.False(t, exists)
	})
}
