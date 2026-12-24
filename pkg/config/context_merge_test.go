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
			{Name: "drop-me", Type: api.ContextTypeText, Text: "inherited", Scope: "template"},
			{Name: "only-base", Type: api.ContextTypeGit, MountPath: "repos/lib", Git: &api.ContextGit{Repository: "https://github.com/org/lib.git", Ref: "main"}, FileMode: &mode644, Scope: "template"},
		},
	}
	override := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "shared", Type: api.ContextTypeText, Text: "override-shared"},
			{Name: "drop-me", Disabled: true},
			{Name: "spec", Type: api.ContextTypeURL, URL: &api.ContextURL{Source: "https://example.com/spec.yaml"}},
		},
	}

	merged := MergeScionConfig(base, override)
	if len(merged.Contexts) != 4 {
		t.Fatalf("expected 4 merged contexts, got %d: %+v", len(merged.Contexts), merged.Contexts)
	}
	if merged.Contexts[0].Name != "only-base" {
		t.Fatalf("unexpected merged.Contexts[0]: %+v", merged.Contexts[0])
	}
	if merged.Contexts[1].Name != "shared" || merged.Contexts[1].Text != "override-shared" || merged.Contexts[1].Scope != "template" {
		t.Fatalf("unexpected merged.Contexts[1]: %+v", merged.Contexts[1])
	}
	if merged.Contexts[2].Name != "drop-me" || !merged.Contexts[2].Disabled {
		t.Fatalf("expected drop-me disabled, got %+v", merged.Contexts[2])
	}
	if merged.Contexts[3].Name != "spec" || merged.Contexts[3].Type != api.ContextTypeURL {
		t.Fatalf("unexpected merged.Contexts[3]: %+v", merged.Contexts[3])
	}

	// Mutating merged pointers must not alias base or override structs.
	*merged.Contexts[0].FileMode = 0o755
	if *base.Contexts[2].FileMode != 0o644 {
		t.Fatalf("base FileMode was mutated: got %#o", *base.Contexts[2].FileMode)
	}
	merged.Contexts[0].Git.Ref = "dev"
	if base.Contexts[2].Git.Ref != "main" {
		t.Fatalf("base Git.Ref was mutated: got %q", base.Contexts[2].Git.Ref)
	}
	merged.Contexts[3].URL.Source = "https://other.example/spec.yaml"
	if override.Contexts[2].URL.Source != "https://example.com/spec.yaml" {
		t.Fatalf("override URL.Source was mutated: got %q", override.Contexts[2].URL.Source)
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
		"contexts:\n  - name: lib\n    type: git\n    mount_path: repos/lib\n    git:\n      repository: https://github.com/org/lib.git\n      ref: main\n      subpath: docs\n      depth: 1\n      recurse_submodules: false\n",
		"contexts:\n  - name: spec\n    type: url\n    url:\n      source: https://example.com/openapi.yaml\n      timeout: 30s\n",
		"contexts:\n  - name: inherited\n    disabled: true\n",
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
		"contexts:\n  - name: Bad Name\n    type: text\n    text: hi\n",
		"contexts:\n  - name: cm\n    type: configmap\n",
		"contexts:\n  - name: rules\n    type: text\n    text: hi\n    unknown: true\n",
		"contexts:\n  - name: mode\n    type: text\n    text: hi\n    mount_path: x.sh\n    file_mode: 2541\n",
		"contexts:\n  - name: spec\n    type: url\n    url:\n      source: https://example.com/a.yaml\n      headers:\n        Authorization: bearer\n",
	}
	for _, doc := range invalid {
		errs, err := ValidateAgentConfig([]byte(doc), "1")
		if err != nil || len(errs) == 0 {
			t.Errorf("invalid %q accepted: errs=%v err=%v", doc, errs, err)
		}
	}
}
