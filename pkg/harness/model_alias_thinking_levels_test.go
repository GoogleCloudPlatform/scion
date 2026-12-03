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

package harness

import (
	"errors"
	"io/fs"
	"reflect"
	"testing"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestEmbeddedHarnessConfigs_ModelAliasThinkingLevelsStrict(t *testing.T) {
	for _, name := range AllHarnessNames() {
		data, err := fs.ReadFile(harnessesEmbed.FS, name+"/"+config.ModelAliasThinkingLevelsSidecarFile)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("%s: read %s: %v", name, config.ModelAliasThinkingLevelsSidecarFile, err)
		}
		levels, err := config.ParseModelAliasThinkingLevelsSidecar(data)
		if err != nil {
			t.Errorf("%s: ParseModelAliasThinkingLevelsSidecar: %v", name, err)
		}
		if len(levels) == 0 {
			t.Errorf("%s: ParseModelAliasThinkingLevelsSidecar returned empty levels", name)
		}
	}
}

func TestDefaultModelAliasThinkingLevels(t *testing.T) {
	got := DefaultModelAliasThinkingLevels("antigravity")
	want := map[string]int{
		"small":       25,
		"medium":      50,
		"large":       50,
		"extra-large": 75,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultModelAliasThinkingLevels(antigravity) = %v, want %v", got, want)
	}
	if got := DefaultModelAliasThinkingLevels("claude"); got != nil {
		t.Fatalf("DefaultModelAliasThinkingLevels(claude) = %v, want nil", got)
	}
	if got := DefaultModelAliasThinkingLevels("nonexistent"); got != nil {
		t.Fatalf("DefaultModelAliasThinkingLevels(nonexistent) = %v, want nil", got)
	}
}

func TestDefaultModel(t *testing.T) {
	if got := DefaultModel("antigravity"); got != "medium" {
		t.Fatalf("DefaultModel(antigravity) = %q, want %q", got, "medium")
	}
	if got := DefaultModel("nonexistent"); got != "" {
		t.Fatalf("DefaultModel(nonexistent) = %q, want empty", got)
	}
}

func TestNewFromEmbedFS_LoadsModelAliasThinkingLevels(t *testing.T) {
	h := newFromEmbedFS("antigravity")
	if h == nil {
		t.Fatal("newFromEmbedFS(antigravity) returned nil")
	}
	d, ok := h.(*DeclarativeGenericHarness)
	if !ok {
		t.Fatalf("unexpected harness type %T", h)
	}
	want := map[string]int{
		"small":       25,
		"medium":      50,
		"large":       50,
		"extra-large": 75,
	}
	if !reflect.DeepEqual(d.entry.ModelAliasThinkingLevels, want) {
		t.Fatalf("antigravity entry.ModelAliasThinkingLevels = %v, want %v", d.entry.ModelAliasThinkingLevels, want)
	}
}
