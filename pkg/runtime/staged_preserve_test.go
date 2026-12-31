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

package runtime

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
)

func TestBuildStaged_PlumbsUpdatedAtAndPreserveIfNewer(t *testing.T) {
	updatedAt := time.Date(2026, 12, 25, 12, 30, 45, 0, time.UTC)
	secrets := []api.ResolvedSecret{
		{
			Name:            "CODEX_AUTH",
			Type:            "file",
			Target:          "~/.codex/auth.json",
			Value:           `{"access_token":"hub"}`,
			UpdatedAt:       updatedAt,
			Version:         5,
			PreserveIfNewer: true,
		},
		{
			Name:            "STATIC_FILE",
			Type:            "file",
			Target:          "~/.certs/ca.pem",
			Value:           "cert-bytes",
			UpdatedAt:       updatedAt,
			Version:         1,
			PreserveIfNewer: false,
		},
	}

	encoded, err := serializeSecrets("/home/scion", secrets)
	if err != nil {
		t.Fatalf("serializeSecrets: %v", err)
	}
	decoded, err := stagedsecrets.Decode(encoded)
	if err != nil {
		t.Fatalf("stagedsecrets.Decode: %v", err)
	}
	if len(decoded.FileSecrets) != 2 {
		t.Fatalf("len(FileSecrets) = %d, want 2", len(decoded.FileSecrets))
	}

	codex := decoded.FileSecrets[0]
	if codex.Name != "CODEX_AUTH" || codex.Target != "/home/scion/.codex/auth.json" {
		t.Fatalf("unexpected codex entry: %+v", codex)
	}
	if !codex.PreserveIfNewer {
		t.Error("CODEX_AUTH PreserveIfNewer = false, want true")
	}
	if !codex.UpdatedAt.Equal(updatedAt) {
		t.Errorf("CODEX_AUTH UpdatedAt = %v, want %v", codex.UpdatedAt, updatedAt)
	}

	static := decoded.FileSecrets[1]
	if static.PreserveIfNewer {
		t.Error("STATIC_FILE PreserveIfNewer = true, want false")
	}
	if !static.UpdatedAt.Equal(updatedAt) {
		t.Errorf("STATIC_FILE UpdatedAt = %v, want %v", static.UpdatedAt, updatedAt)
	}
}
