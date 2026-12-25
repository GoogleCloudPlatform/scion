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

package gemini

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestSpokenPlayTool_DeclaredOnlyWhenEnabled(t *testing.T) {
	on, _ := json.Marshal(buildSetupEnvelope(Config{SpokenPlayTool: true}))
	off, _ := json.Marshal(buildSetupEnvelope(Config{}))
	if !strings.Contains(string(on), voiceproto.PendingReplyToolName) {
		t.Fatal("play_pending_reply must be declared when enabled")
	}
	if strings.Contains(string(off), voiceproto.PendingReplyToolName) {
		t.Fatal("play_pending_reply must not be declared when disabled")
	}
}

func TestSpokenPlayTool_ExtractGatingAndExclusivity(t *testing.T) {
	call := wireFunctionCall{ID: "c1", Name: voiceproto.PendingReplyToolName, Args: map[string]any{"action": "list"}}
	if _, err := extractPlanToolCallWithCaps([]wireFunctionCall{call}, false, false, false, false); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Fatalf("disabled tool call must be rejected, got %v", err)
	}
	if got, err := extractPlanToolCallWithCaps([]wireFunctionCall{call}, false, false, false, true); err != nil || got.Name != voiceproto.PendingReplyToolName {
		t.Fatalf("enabled call = %+v, %v", got, err)
	}
	send := wireFunctionCall{ID: "c2", Name: sendAgentMessageToolName, Args: map[string]any{}}
	if _, err := extractPlanToolCallWithCaps([]wireFunctionCall{call, send}, false, false, false, true); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Fatalf("play_pending_reply combined with send must be rejected, got %v", err)
	}
}
