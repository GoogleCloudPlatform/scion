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
	env := buildSetupEnvelope(Config{SpokenPlayTool: true})
	on, _ := json.Marshal(env)
	off, _ := json.Marshal(buildSetupEnvelope(Config{}))
	if !strings.Contains(string(on), voiceproto.PendingReplyToolName) {
		t.Fatal("play_pending_reply must be declared when enabled")
	}
	if strings.Contains(string(off), voiceproto.PendingReplyToolName) {
		t.Fatal("play_pending_reply must not be declared when disabled")
	}
	// Gemini has ProviderHasVerifiedSpeechInput == false: must declare only
	// navigate_updates and list, never play_pending/play_it/play_ordinal/play_sender.
	var found *wireFunctionDeclaration
	for _, tool := range env.Setup.Tools {
		for i := range tool.FunctionDeclarations {
			if tool.FunctionDeclarations[i].Name == voiceproto.PendingReplyToolName {
				found = &tool.FunctionDeclarations[i]
				break
			}
		}
	}
	if found == nil {
		t.Fatal("play_pending_reply declaration not found in setup envelope")
	}
	if !strings.Contains(found.Description, "Tap Play on the reply card.") {
		t.Fatalf("Gemini play_pending_reply description missing honest tap hint: %q", found.Description)
	}
	declJSON, _ := json.Marshal(found)
	declStr := string(declJSON)
	for _, want := range []string{"navigate_updates", "list"} {
		if !strings.Contains(declStr, want) {
			t.Errorf("Gemini play_pending_reply missing allowed action %q: %s", want, declStr)
		}
	}
	for _, forbid := range []string{"play_pending", "play_it", "play_ordinal", "play_sender"} {
		// Note: tool name itself is "play_pending_reply", so check quoted enum/action tokens.
		if strings.Contains(declStr, `"`+forbid+`"`) {
			t.Errorf("Gemini play_pending_reply must not declare unverified playback action %q: %s", forbid, declStr)
		}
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
