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
)

func TestSendBodyDescriptionPreservesWording(t *testing.T) {
	raw, err := json.Marshal(sendAgentMessageTool())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), strings.Trim(mustJSONString(t, voiceproto.SendBodyToolDescription), `"`)) {
		t.Fatalf("send tool lacks shared body description: %s", raw)
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
