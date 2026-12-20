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

package config

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestMergeScionConfig_GitIdentity(t *testing.T) {
	base := &api.ScionConfig{
		GitIdentity: &api.GitIdentityConfig{
			Mode:  api.GitIdentityModeCustom,
			Name:  "Base Bot",
			Email: "base@example.com",
		},
	}

	t.Run("nil_override_preserves_base", func(t *testing.T) {
		merged := MergeScionConfig(base, &api.ScionConfig{Model: "medium"})
		if merged.GitIdentity == nil || merged.GitIdentity.Name != "Base Bot" {
			t.Fatalf("got %+v, want base GitIdentity preserved", merged.GitIdentity)
		}
	})

	t.Run("non_nil_override_replaces_and_deep_copies", func(t *testing.T) {
		override := &api.ScionConfig{
			GitIdentity: &api.GitIdentityConfig{
				Mode: api.GitIdentityModeDelegator,
			},
		}
		merged := MergeScionConfig(base, override)
		if merged.GitIdentity == nil || merged.GitIdentity.Mode != api.GitIdentityModeDelegator {
			t.Fatalf("got %+v, want delegator", merged.GitIdentity)
		}
		override.GitIdentity.Mode = api.GitIdentityModeDefault
		if merged.GitIdentity.Mode != api.GitIdentityModeDelegator {
			t.Errorf("mutating override mutated merged GitIdentity (aliasing bug)")
		}
	})
}

func TestAgentV1Schema_GitIdentity(t *testing.T) {
	validCases := []string{
		"schema_version: \"1\"\ngit_identity:\n  mode: default\n",
		"schema_version: \"1\"\ngit_identity:\n  mode: delegator\n",
		"schema_version: \"1\"\ngit_identity:\n  mode: custom\n  name: Release Bot\n  email: release@example.com\n",
	}
	for _, y := range validCases {
		errs, err := ValidateAgentConfig([]byte(y), "1")
		if err != nil {
			t.Fatalf("ValidateAgentConfig error for %q: %v", y, err)
		}
		if len(errs) != 0 {
			t.Errorf("expected valid schema for %q, got errors: %v", y, errs)
		}
	}

	invalidCases := []string{
		"schema_version: \"1\"\ngit_identity:\n  mode: bot\n",
		"schema_version: \"1\"\ngit_identity:\n  mode: co-authored\n",
		"schema_version: \"1\"\ngit_identity:\n  name: Missing Mode\n",
	}
	for _, y := range invalidCases {
		errs, err := ValidateAgentConfig([]byte(y), "1")
		if err != nil {
			t.Fatalf("ValidateAgentConfig error for %q: %v", y, err)
		}
		if len(errs) == 0 {
			t.Errorf("expected schema validation errors for %q, got none", y)
		}
	}
}
