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

package telemetrycontract

import (
	"strings"
	"testing"
)

func TestValidateHubID(t *testing.T) {
	if MaxHubIDBytes != 128 {
		t.Fatalf("MaxHubIDBytes = %d, want 128", MaxHubIDBytes)
	}

	valid := []string{
		"hub-1",
		"hub_prod:us-east.1",
		"a",
		strings.Repeat("x", 128),
	}
	for _, id := range valid {
		if err := ValidateHubID(id); err != nil {
			t.Errorf("ValidateHubID(%q) unexpected error: %v", id, err)
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		" hub-1",
		"hub-1 ",
		"hub/1",
		"hub\\1",
		"hub 1",
		"hub\x001",
		strings.Repeat("x", 129),
	}
	for _, id := range invalid {
		if err := ValidateHubID(id); err == nil {
			t.Errorf("ValidateHubID(%q) expected error, got nil", id)
		}
	}
}
