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

package harness

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestAdvancedCapabilitiesDefaults(t *testing.T) {
	tests := []struct {
		name                string
		harness             string
		expectMaxTurns      api.SupportLevel
		expectMaxModelCalls api.SupportLevel
		expectMaxDuration   api.SupportLevel
		expectAuthFile      api.SupportLevel
		expectVertexAI      api.SupportLevel
		expectBedrock       api.SupportLevel
		expectSystemPrompt  api.SupportLevel
		expectResume        api.SupportLevel
	}{
		{
			name:                "gemini-cli",
			harness:             "gemini-cli",
			expectMaxTurns:      api.SupportYes,
			expectMaxModelCalls: api.SupportYes,
			expectMaxDuration:   api.SupportYes,
			expectAuthFile:      api.SupportYes,
			expectVertexAI:      api.SupportYes,
			expectBedrock:       "",
			expectSystemPrompt:  api.SupportYes,
			expectResume:        api.SupportYes,
		},
		{
			// Claude capabilities come from harnesses/claude/config.yaml
			// via DeclarativeGenericHarness loaded from the embed FS.
			name:                "claude",
			harness:             "claude",
			expectMaxTurns:      api.SupportYes,
			expectMaxModelCalls: api.SupportNo,
			expectMaxDuration:   api.SupportYes,
			expectAuthFile:      api.SupportYes,
			expectVertexAI:      api.SupportYes,
			expectBedrock:       api.SupportYes,
			expectSystemPrompt:  api.SupportYes,
			expectResume:        api.SupportYes,
		},
		{
			name:                "generic",
			harness:             "missing-harness-name",
			expectMaxTurns:      api.SupportNo,
			expectMaxModelCalls: api.SupportNo,
			expectMaxDuration:   api.SupportYes,
			expectAuthFile:      api.SupportYes,
			expectVertexAI:      api.SupportYes,
			expectBedrock:       api.SupportYes,
			expectSystemPrompt:  api.SupportPartial,
			expectResume:        api.SupportNo,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			caps := New(tc.harness).AdvancedCapabilities()
			if caps.Limits.MaxTurns.Support != tc.expectMaxTurns {
				t.Fatalf("max_turns = %q, want %q", caps.Limits.MaxTurns.Support, tc.expectMaxTurns)
			}
			if caps.Limits.MaxModelCalls.Support != tc.expectMaxModelCalls {
				t.Fatalf("max_model_calls = %q, want %q", caps.Limits.MaxModelCalls.Support, tc.expectMaxModelCalls)
			}
			if caps.Limits.MaxDuration.Support != tc.expectMaxDuration {
				t.Fatalf("max_duration = %q, want %q", caps.Limits.MaxDuration.Support, tc.expectMaxDuration)
			}
			if caps.Auth.AuthFile.Support != tc.expectAuthFile {
				t.Fatalf("auth_file = %q, want %q", caps.Auth.AuthFile.Support, tc.expectAuthFile)
			}
			if caps.Auth.VertexAI.Support != tc.expectVertexAI {
				t.Fatalf("vertex_ai = %q, want %q", caps.Auth.VertexAI.Support, tc.expectVertexAI)
			}
			if caps.Auth.Bedrock.Support != tc.expectBedrock {
				t.Fatalf("bedrock = %q, want %q", caps.Auth.Bedrock.Support, tc.expectBedrock)
			}
			if caps.Prompts.SystemPrompt.Support != tc.expectSystemPrompt {
				t.Fatalf("system_prompt = %q, want %q", caps.Prompts.SystemPrompt.Support, tc.expectSystemPrompt)
			}
			if caps.Resume.Support != tc.expectResume {
				t.Fatalf("resume = %q, want %q", caps.Resume.Support, tc.expectResume)
			}
		})
	}
}

func TestGeminiCLIMCPCapabilities(t *testing.T) {
	caps := New("gemini-cli").AdvancedCapabilities()
	if caps.MCP.Stdio.Support != api.SupportYes {
		t.Errorf("mcp.stdio = %q, want %q", caps.MCP.Stdio.Support, api.SupportYes)
	}
	if caps.MCP.SSE.Support != api.SupportYes {
		t.Errorf("mcp.sse = %q, want %q", caps.MCP.SSE.Support, api.SupportYes)
	}
	if caps.MCP.StreamableHTTP.Support != api.SupportYes {
		t.Errorf("mcp.streamable_http = %q, want %q", caps.MCP.StreamableHTTP.Support, api.SupportYes)
	}
	if caps.MCP.ProjectScope.Support != api.SupportNo {
		t.Errorf("mcp.project_scope = %q, want %q", caps.MCP.ProjectScope.Support, api.SupportNo)
	}
	if caps.MCP.ProjectScope.Reason == "" {
		t.Errorf("mcp.project_scope.reason is empty, want non-empty explanation")
	}
}
