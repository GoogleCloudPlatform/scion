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

package runtimebroker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestAgentInfoToResponse_CarriesResolvedImageDigest(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	resp := AgentInfoToResponse(api.AgentInfo{
		Name:                "a",
		ResolvedImageDigest: digest,
	})
	if resp.ResolvedImageDigest != digest {
		t.Fatalf("ResolvedImageDigest = %q, want %q", resp.ResolvedImageDigest, digest)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"resolvedImageDigest":"`+digest+`"`) {
		t.Fatalf("marshaled AgentResponse missing resolvedImageDigest: %s", raw)
	}

	emptyResp := AgentInfoToResponse(api.AgentInfo{Name: "b"})
	rawEmpty, err := json.Marshal(emptyResp)
	if err != nil {
		t.Fatalf("json.Marshal(empty): %v", err)
	}
	if strings.Contains(string(rawEmpty), "resolvedImageDigest") {
		t.Fatalf("empty ResolvedImageDigest should be omitted: %s", rawEmpty)
	}
}
