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

package cmd

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestSourceTagFlagRegistrationAndApply(t *testing.T) {
	if createCmd.Flags().Lookup("source-tag") == nil {
		t.Fatal("createCmd is missing --source-tag flag")
	}
	if startCmd.Flags().Lookup("source-tag") == nil {
		t.Fatal("startCmd is missing --source-tag flag")
	}

	origTag := sourceTagFlag
	origModel := modelFlag
	origThink := thinkingLevelFlag
	t.Cleanup(func() {
		sourceTagFlag = origTag
		modelFlag = origModel
		thinkingLevelFlag = origThink
	})
	modelFlag = ""
	thinkingLevelFlag = ""

	t.Run("sets_source_tag_on_nil_config", func(t *testing.T) {
		sourceTagFlag = "shared-pool/warm-main"
		cfg, err := applyModelFlags(nil, nil)
		if err != nil {
			t.Fatalf("applyModelFlags: %v", err)
		}
		if cfg == nil || cfg.Substrate == nil || cfg.Substrate.SourceTag != "shared-pool/warm-main" {
			t.Fatalf("cfg.Substrate = %+v, want shared-pool/warm-main", cfg)
		}
	})

	t.Run("overrides_inline_config_source_tag", func(t *testing.T) {
		sourceTagFlag = "cli-tag"
		base := &api.ScionConfig{Substrate: &api.SubstrateConfig{SourceTag: "file-tag"}}
		cfg, err := applyModelFlags(nil, base)
		if err != nil {
			t.Fatalf("applyModelFlags: %v", err)
		}
		if cfg.Substrate.SourceTag != "cli-tag" {
			t.Fatalf("SourceTag = %q, want cli-tag", cfg.Substrate.SourceTag)
		}
	})

	t.Run("rejects_invalid_source_tag", func(t *testing.T) {
		sourceTagFlag = "../bad/tag"
		if _, err := applyModelFlags(nil, nil); err == nil {
			t.Fatal("expected error for invalid --source-tag, got nil")
		}
	})
}
