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

package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
)

func TestSpokenPlayTool_DeclaredOnlyWhenEnabled(t *testing.T) {
	on, _ := json.Marshal(planningTools(Config{SpokenPlayTool: true}))
	off, _ := json.Marshal(planningTools(Config{}))
	if !strings.Contains(string(on), voiceproto.PendingReplyToolName) {
		t.Fatal("play_pending_reply must be declared when enabled")
	}
	if strings.Contains(string(off), voiceproto.PendingReplyToolName) {
		t.Fatal("play_pending_reply must not be declared when disabled")
	}
	for _, want := range []string{`"navigate_updates"`, `"list"`, `"play_pending"`, `"play_it"`, `"play_ordinal"`, `"play_sender"`} {
		if !strings.Contains(string(on), want) {
			t.Errorf("verified OpenAI play_pending_reply missing action %s", want)
		}
	}
	unverifiedSnap := catalog.Resolve(catalog.SessionFacts{
		Provider:                       "openai",
		ProviderHasVerifiedSpeechInput: false,
	})
	unverifiedJSON, _ := json.Marshal(planningTools(Config{SpokenPlayTool: true, Catalog: &unverifiedSnap}))
	for _, want := range []string{`"navigate_updates"`, `"list"`} {
		if !strings.Contains(string(unverifiedJSON), want) {
			t.Errorf("unverified play_pending_reply missing action %s", want)
		}
	}
	for _, forbid := range []string{`"play_pending"`, `"play_it"`, `"play_ordinal"`, `"play_sender"`} {
		if strings.Contains(string(unverifiedJSON), forbid) {
			t.Errorf("unverified play_pending_reply must not declare %s: %s", forbid, string(unverifiedJSON))
		}
	}
}
