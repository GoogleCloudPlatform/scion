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

func TestMergeScionConfig_Contexts(t *testing.T) {
	mode644 := uint32(0o644)
	base := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "shared", Type: api.ContextTypeText, Text: "base-shared", Scope: "template"},
			{Name: "only-base", Type: api.ContextTypeText, Text: "keep-me", FileMode: &mode644, MountPath: "base.txt", Scope: "template"},
		},
	}
	override := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "shared", Type: api.ContextTypeText, Text: "override-shared"},
			{Name: "only-override", Type: api.ContextTypeRuntime},
		},
	}

	merged := MergeScionConfig(base, override)
	if len(merged.Contexts) != 3 {
		t.Fatalf("expected 3 merged contexts, got %d: %+v", len(merged.Contexts), merged.Contexts)
	}
	if merged.Contexts[0].Name != "only-base" || merged.Contexts[0].Text != "keep-me" {
		t.Fatalf("unexpected merged.Contexts[0]: %+v", merged.Contexts[0])
	}
	if merged.Contexts[1].Name != "shared" || merged.Contexts[1].Text != "override-shared" || merged.Contexts[1].Scope != "template" {
		t.Fatalf("unexpected merged.Contexts[1]: %+v", merged.Contexts[1])
	}
	if merged.Contexts[2].Name != "only-override" || merged.Contexts[2].Type != api.ContextTypeRuntime || merged.Contexts[2].Scope != "template" {
		t.Fatalf("unexpected merged.Contexts[2]: %+v", merged.Contexts[2])
	}

	// Mutating merged FileMode must not alias base's pointer.
	*merged.Contexts[0].FileMode = 0o755
	if *base.Contexts[1].FileMode != 0o644 {
		t.Fatalf("base FileMode was mutated: got %#o", *base.Contexts[1].FileMode)
	}
}

func TestMergeScionConfig_ContextsEmptyOverrideKeepsBase(t *testing.T) {
	base := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "base-ctx", Type: api.ContextTypeText, Text: "hello"},
		},
	}
	merged := MergeScionConfig(base, &api.ScionConfig{})
	if len(merged.Contexts) != 1 || merged.Contexts[0].Name != "base-ctx" {
		t.Fatalf("expected base context preserved, got %+v", merged.Contexts)
	}
}

func TestAgentSchema_Contexts(t *testing.T) {
	valid := []string{
		"contexts:\n  - name: rules\n    type: text\n    text: follow gofmt\n",
		"contexts:\n  - name: guide\n    type: file\n    path: context/guide.md\n    mount_path: .context/guide.md\n    file_mode: 420\n    optional: true\n    scope: template\n",
		"contexts:\n  - name: meta\n    type: runtime\n",
		"contexts: []\n",
	}
	for _, doc := range valid {
		errs, err := ValidateAgentConfig([]byte(doc), "1")
		if err != nil || len(errs) != 0 {
			t.Errorf("valid %q: errs=%v err=%v", doc, errs, err)
		}
	}
	invalid := []string{
		"contexts:\n  - type: text\n    text: missing name\n",
		"contexts:\n  - name: rules\n",
		"contexts:\n  - name: Bad Name\n    type: text\n    text: hi\n",
		"contexts:\n  - name: repo\n    type: git\n",
		"contexts:\n  - name: rules\n    type: text\n    text: hi\n    unknown: true\n",
		"contexts:\n  - name: mode\n    type: text\n    text: hi\n    mount_path: x.sh\n    file_mode: 2541\n",
	}
	for _, doc := range invalid {
		errs, err := ValidateAgentConfig([]byte(doc), "1")
		if err != nil || len(errs) == 0 {
			t.Errorf("invalid %q accepted: errs=%v err=%v", doc, errs, err)
		}
	}
}
