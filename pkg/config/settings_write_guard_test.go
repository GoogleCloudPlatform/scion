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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsWriteGuard_RefusesNewInvalidKeysAcrossWritePaths(t *testing.T) {
	const invalidRuntimeYAML = "schema_version: \"1\"\nruntimes:\n  gke:\n    type: kubernetes\n    resources:\n      limits:\n        memory: 16Gi\n"
	const validRuntimeYAML = "schema_version: \"1\"\nruntimes:\n  gke:\n    type: kubernetes\n    namespace: agents\n"

	t.Run("WriteSettingsFileLocked", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "settings.yaml")
		lock, err := LockSettingsDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Unlock()

		err = WriteSettingsFileLocked(lock, path, []byte(invalidRuntimeYAML))
		if !errors.Is(err, ErrInvalidSettingsKeys) || !strings.Contains(err.Error(), "runtimes.gke.resources") {
			t.Fatalf("expected ErrInvalidSettingsKeys naming runtimes.gke.resources, got %v", err)
		}
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("refused write must not create %s", path)
		}

		if err := WriteSettingsFileLocked(lock, path, []byte(validRuntimeYAML)); err != nil {
			t.Fatalf("valid write failed: %v", err)
		}
	})

	t.Run("CreateSettingsFileIfMissing", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "settings.yaml")

		err := CreateSettingsFileIfMissing(path, []byte(invalidRuntimeYAML))
		if !errors.Is(err, ErrInvalidSettingsKeys) || !strings.Contains(err.Error(), "runtimes.gke.resources") {
			t.Fatalf("expected ErrInvalidSettingsKeys naming runtimes.gke.resources, got %v", err)
		}
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("refused write must not create %s", path)
		}
	})

	t.Run("RewriteSettingsFile", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "settings.yaml")
		if err := os.WriteFile(path, []byte(validRuntimeYAML), 0o600); err != nil {
			t.Fatal(err)
		}

		err := RewriteSettingsFile(dir, func(_ string, _ []byte) ([]byte, error) {
			return []byte(invalidRuntimeYAML), nil
		})
		if !errors.Is(err, ErrInvalidSettingsKeys) || !strings.Contains(err.Error(), "runtimes.gke.resources") {
			t.Fatalf("expected ErrInvalidSettingsKeys naming runtimes.gke.resources, got %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != validRuntimeYAML {
			t.Fatalf("file was modified after refused rewrite:\n%s", got)
		}
	})

	t.Run("PrepareSettingsPathEdits_Commit", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "settings.yaml")
		if err := os.WriteFile(path, []byte(validRuntimeYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		lock, err := LockSettingsDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Unlock()

		staged, err := PrepareSettingsPathEdits(dir, []SettingsPathEdit{
			{Path: []string{"runtimes", "gke", "resources"}, Value: map[string]any{"limits": map[string]any{"memory": "16Gi"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		err = staged.Commit(lock)
		if !errors.Is(err, ErrInvalidSettingsKeys) || !strings.Contains(err.Error(), "runtimes.gke.resources") {
			t.Fatalf("expected ErrInvalidSettingsKeys naming runtimes.gke.resources, got %v", err)
		}
	})

	t.Run("UpdateSetting_RejectsUnknownRuntimeKey", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		err := UpdateSetting("", "runtimes.gke.resources", "16Gi", true)
		if err == nil || !strings.Contains(err.Error(), "runtimes.gke.resources") {
			t.Fatalf("expected error naming runtimes.gke.resources, got %v", err)
		}
	})
}

func TestSettingsWriteGuard_PreExistingStrayKeySurvivesUnrelatedEditAndCanBeRemoved(t *testing.T) {
	const handEditedYAML = "schema_version: \"1\"\nruntimes:\n  gke:\n    type: kubernetes\n    resources:\n      limits:\n        memory: 16Gi\n"

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	globalDir := filepath.Join(tmpHome, ".scion")
	if err := os.MkdirAll(globalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(globalDir, "settings.yaml")
	if err := os.WriteFile(settingsPath, []byte(handEditedYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unrelated CLI setting update must not be blocked by a pre-existing hand-edited stray key.
	if err := UpdateSetting("", "default_template", "claude", true); err != nil {
		t.Fatalf("unrelated UpdateSetting failed: %v", err)
	}

	// Adding a second invalid key must still be refused.
	lock, err := LockSettingsDir(globalDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	withExtra := handEditedYAML + "    bogus_key: true\n"
	err = WriteSettingsFileLocked(lock, settingsPath, []byte(withExtra))
	if !errors.Is(err, ErrInvalidSettingsKeys) || !strings.Contains(err.Error(), "runtimes.gke.bogus_key") {
		t.Fatalf("expected ErrInvalidSettingsKeys naming runtimes.gke.bogus_key, got %v", err)
	}

	// Removing the pre-existing stray key must succeed.
	const cleaned = "schema_version: \"1\"\ndefault_template: claude\nruntimes:\n  gke:\n    type: kubernetes\n"
	if err := WriteSettingsFileLocked(lock, settingsPath, []byte(cleaned)); err != nil {
		t.Fatalf("removing stray key failed: %v", err)
	}
}

func TestValidateSettings_RejectsUnknownRuntimeEntryKeyWithPath(t *testing.T) {
	const bad = "schema_version: \"1\"\nruntimes:\n  gke:\n    type: kubernetes\n    resources:\n      limits:\n        memory: 16Gi\n"
	errs, err := ValidateSettings([]byte(bad), "1")
	if err != nil {
		t.Fatalf("ValidateSettings error: %v", err)
	}
	if len(errs) == 0 {
		t.Fatal("expected validation error for runtimes.gke.resources, got none")
	}
	var found bool
	for _, e := range errs {
		if strings.Contains(e.Path, "runtimes/gke") && strings.Contains(e.Message, "resources") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected error with path runtimes/gke naming resources, got %v", errs)
	}
}
