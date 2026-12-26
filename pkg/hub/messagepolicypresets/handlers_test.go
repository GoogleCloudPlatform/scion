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

package messagepolicypresets

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
)

func TestHandleList_GET(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/message-policy-presets", nil)
	HandleList(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp ListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(resp.Presets) == 0 {
		t.Fatal("expected at least one preset in response")
	}
	found := false
	for _, p := range resp.Presets {
		if p.ID == messagepolicy.PresetIDUseDecisionsForChoices {
			found = true
			if p.Policy.Mode != messagepolicy.ModeEnforce {
				t.Errorf("mode = %q, want %q", p.Policy.Mode, messagepolicy.ModeEnforce)
			}
		}
	}
	if !found {
		t.Errorf("preset %q missing from response", messagepolicy.PresetIDUseDecisionsForChoices)
	}
}

func TestHandleList_MethodNotAllowed(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/message-policy-presets", nil)
	HandleList(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}
