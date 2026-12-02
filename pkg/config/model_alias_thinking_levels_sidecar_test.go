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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const validAliasLevelsYAML = `schema_version: 1
levels:
  small: 25
  medium: 50
  large: 50
  extra-large: 75
`

const aliasLevelsTestConfig = `harness: antigravity
image: scion-antigravity:latest
model: medium
model_aliases:
  small: gemini-4-hydrogen
  medium: gemini-4-hydrogen
  large: gemini-4-neon
  extra-large: gemini-4-neon
`

func TestParseModelAliasThinkingLevelsSidecar_Valid(t *testing.T) {
	got, err := ParseModelAliasThinkingLevelsSidecar([]byte(validAliasLevelsYAML))
	if err != nil {
		t.Fatalf("ParseModelAliasThinkingLevelsSidecar() error = %v", err)
	}
	want := map[string]int{
		"small":       25,
		"medium":      50,
		"large":       50,
		"extra-large": 75,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	// Boundary values 0 and 100 are valid.
	got, err = ParseModelAliasThinkingLevelsSidecar([]byte("schema_version: 1\nlevels:\n  small: 0\n  extra-large: 100\n"))
	if err != nil {
		t.Fatalf("boundary values error = %v", err)
	}
	if got["small"] != 0 || got["extra-large"] != 100 {
		t.Fatalf("got %v, want small=0 extra-large=100", got)
	}

	// Empty levels map returns nil without error.
	got, err = ParseModelAliasThinkingLevelsSidecar([]byte("schema_version: 1\nlevels: {}\n"))
	if err != nil {
		t.Fatalf("empty levels error = %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil for empty levels, got %v", got)
	}
}

func TestParseModelAliasThinkingLevelsSidecar_Invalid(t *testing.T) {
	cases := map[string]string{
		"empty document":         "",
		"missing schema_version": "levels:\n  small: 25\n",
		"wrong schema_version":   "schema_version: 2\nlevels:\n  small: 25\n",
		"unknown top-level key":  "schema_version: 1\nextra: true\nlevels:\n  small: 25\n",
		"unknown alias key":      "schema_version: 1\nlevels:\n  xxl: 80\n",
		"shorthand alias key":    "schema_version: 1\nlevels:\n  xl: 75\n",
		"negative level":         "schema_version: 1\nlevels:\n  small: -1\n",
		"level above 100":        "schema_version: 1\nlevels:\n  large: 101\n",
		"non-integer level":      "schema_version: 1\nlevels:\n  large: high\n",
		"invalid yaml":           ":::bad:::",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseModelAliasThinkingLevelsSidecar([]byte(doc)); err == nil {
				t.Fatalf("expected error for %s, got nil", name)
			}
		})
	}
}

func TestLoadHarnessConfigDir_ModelAliasThinkingLevelsSidecar(t *testing.T) {
	t.Run("valid sidecar loaded", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(aliasLevelsTestConfig), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ModelAliasThinkingLevelsSidecarFile), []byte(validAliasLevelsYAML), 0644); err != nil {
			t.Fatal(err)
		}
		hc, err := LoadHarnessConfigDir(dir)
		if err != nil {
			t.Fatalf("LoadHarnessConfigDir() error = %v", err)
		}
		want := map[string]int{"small": 25, "medium": 50, "large": 50, "extra-large": 75}
		if !reflect.DeepEqual(hc.Config.ModelAliasThinkingLevels, want) {
			t.Fatalf("ModelAliasThinkingLevels = %v, want %v", hc.Config.ModelAliasThinkingLevels, want)
		}
	})

	t.Run("missing sidecar leaves nil", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(aliasLevelsTestConfig), 0644); err != nil {
			t.Fatal(err)
		}
		hc, err := LoadHarnessConfigDir(dir)
		if err != nil {
			t.Fatalf("LoadHarnessConfigDir() error = %v", err)
		}
		if hc.Config.ModelAliasThinkingLevels != nil {
			t.Fatalf("expected nil, got %v", hc.Config.ModelAliasThinkingLevels)
		}
	})

	t.Run("invalid sidecar warns and leaves nil without failing load", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(aliasLevelsTestConfig), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ModelAliasThinkingLevelsSidecarFile), []byte("schema_version: 99\nlevels:\n  small: 25\n"), 0644); err != nil {
			t.Fatal(err)
		}
		hc, err := LoadHarnessConfigDir(dir)
		if err != nil {
			t.Fatalf("LoadHarnessConfigDir() must not fail on invalid sidecar: %v", err)
		}
		if hc.Config.ModelAliasThinkingLevels != nil {
			t.Fatalf("expected nil on invalid sidecar, got %v", hc.Config.ModelAliasThinkingLevels)
		}
	})
}

func TestLoadHarnessConfigFromFiles_ModelAliasThinkingLevelsSidecar(t *testing.T) {
	t.Run("valid sidecar loaded", func(t *testing.T) {
		hc, err := LoadHarnessConfigFromFiles("antigravity", "/hub/antigravity", func(name string) ([]byte, error) {
			switch name {
			case "config.yaml":
				return []byte(aliasLevelsTestConfig), nil
			case ModelAliasThinkingLevelsSidecarFile:
				return []byte(validAliasLevelsYAML), nil
			default:
				return nil, fs.ErrNotExist
			}
		})
		if err != nil {
			t.Fatalf("LoadHarnessConfigFromFiles() error = %v", err)
		}
		if hc.Config.ModelAliasThinkingLevels["extra-large"] != 75 {
			t.Fatalf("expected extra-large=75, got %v", hc.Config.ModelAliasThinkingLevels)
		}
	})

	t.Run("unreadable sidecar leaves nil without failing load", func(t *testing.T) {
		hc, err := LoadHarnessConfigFromFiles("antigravity", "/hub/antigravity-err", func(name string) ([]byte, error) {
			switch name {
			case "config.yaml":
				return []byte(aliasLevelsTestConfig), nil
			case ModelAliasThinkingLevelsSidecarFile:
				return nil, errors.New("read failed")
			default:
				return nil, fs.ErrNotExist
			}
		})
		if err != nil {
			t.Fatalf("LoadHarnessConfigFromFiles() must not fail on sidecar read error: %v", err)
		}
		if hc.Config.ModelAliasThinkingLevels != nil {
			t.Fatalf("expected nil, got %v", hc.Config.ModelAliasThinkingLevels)
		}
	})
}

func TestProvisionerOwnedFiles_IncludesModelAliasThinkingLevels(t *testing.T) {
	if !isProvisionerOwnedFile(ModelAliasThinkingLevelsSidecarFile) {
		t.Fatalf("expected %s to be a provisioner-owned file", ModelAliasThinkingLevelsSidecarFile)
	}
	if !isHarnessConfigRootSupportFile(ModelAliasThinkingLevelsSidecarFile) {
		t.Fatalf("expected %s to be a root support file", ModelAliasThinkingLevelsSidecarFile)
	}
}
