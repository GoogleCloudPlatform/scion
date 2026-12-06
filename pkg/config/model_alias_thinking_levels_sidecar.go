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
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"gopkg.in/yaml.v3"
)

// ModelAliasThinkingLevelsSidecarFile is the harness-config bundle file that
// declares canonical 0-100 thinking levels per model size alias (small,
// medium, large, extra-large).
//
// It lives next to config.yaml instead of inside config.yaml for the same
// reason as AgentPluginsSidecarFile, NoAuthEnvSidecarFile, and
// UsageSidecarFile: deployed binaries validate config.yaml against a strict
// schema that rejects unknown keys (ptone/scion#5196). Older binaries ignore
// unknown bundle files, and the file travels with the bundle on seeding and
// harness-config upgrade without requiring image rebuilds.
const ModelAliasThinkingLevelsSidecarFile = "model-alias-thinking-levels.yaml"

// ModelAliasThinkingLevelsSidecarSchemaVersion is the supported schema_version
// of model-alias-thinking-levels.yaml.
const ModelAliasThinkingLevelsSidecarSchemaVersion = 1

type modelAliasThinkingLevelsSidecarDoc struct {
	SchemaVersion int            `yaml:"schema_version"`
	Levels        map[string]int `yaml:"levels"`
}

// ParseModelAliasThinkingLevelsSidecar strictly parses and validates the bytes
// of a ModelAliasThinkingLevelsSidecarFile (schema_version: 1). Unknown keys
// are rejected. Every key in levels must be a canonical size alias in
// KnownModelAliases and every value must be in 0..100. Runtime loaders do not
// fail on its error (they warn and leave the levels nil); tests of the bundled
// files call it directly so a bad bundled file fails CI.
func ParseModelAliasThinkingLevelsSidecar(data []byte) (map[string]int, error) {
	var doc modelAliasThinkingLevelsSidecarDoc
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("invalid %s: schema_version must be %d, got 0", ModelAliasThinkingLevelsSidecarFile, ModelAliasThinkingLevelsSidecarSchemaVersion)
		}
		return nil, fmt.Errorf("invalid %s: %w", ModelAliasThinkingLevelsSidecarFile, err)
	}
	if doc.SchemaVersion != ModelAliasThinkingLevelsSidecarSchemaVersion {
		return nil, fmt.Errorf("invalid %s: schema_version must be %d, got %d", ModelAliasThinkingLevelsSidecarFile, ModelAliasThinkingLevelsSidecarSchemaVersion, doc.SchemaVersion)
	}
	if _, err := ValidateModelAliasThinkingLevels(doc.Levels, nil); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", ModelAliasThinkingLevelsSidecarFile, err)
	}
	if len(doc.Levels) == 0 {
		return nil, nil
	}
	return maps.Clone(doc.Levels), nil
}

// ApplyModelAliasThinkingLevelsSidecarBytes parses raw
// model-alias-thinking-levels.yaml bytes and records the levels on entry.
// Invalid or unsupported-version content logs a deduplicated warning and
// leaves entry.ModelAliasThinkingLevels nil; it never fails the harness-config
// load.
func ApplyModelAliasThinkingLevelsSidecarBytes(entry *HarnessConfigEntry, data []byte, where string) {
	levels, err := ParseModelAliasThinkingLevelsSidecar(data)
	if err != nil {
		warnModelAliasThinkingLevelsSidecar(where, err)
		entry.ModelAliasThinkingLevels = nil
		return
	}
	if len(levels) > 0 && len(entry.ModelAliases) > 0 {
		if warns, _ := ValidateModelAliasThinkingLevels(levels, entry.ModelAliases); len(warns) > 0 {
			for _, w := range warns {
				warnModelAliasThinkingLevelsSidecar(where, errors.New(w))
			}
		}
	}
	entry.ModelAliasThinkingLevels = levels
}

// ApplyModelAliasThinkingLevelsSidecarError records an unreadable/oversize
// model-alias-thinking-levels.yaml error on entry by logging a deduplicated
// warning and leaving entry.ModelAliasThinkingLevels nil.
func ApplyModelAliasThinkingLevelsSidecarError(entry *HarnessConfigEntry, err error, where string) {
	warnModelAliasThinkingLevelsSidecar(where, fmt.Errorf("invalid %s: %w", ModelAliasThinkingLevelsSidecarFile, err))
	entry.ModelAliasThinkingLevels = nil
}

// ApplyModelAliasThinkingLevelsSidecarDir records dir's
// ModelAliasThinkingLevelsSidecarFile on entry. A missing file leaves entry
// unchanged; an unreadable or invalid one warns and leaves
// ModelAliasThinkingLevels nil.
func ApplyModelAliasThinkingLevelsSidecarDir(entry *HarnessConfigEntry, dir string) {
	p := filepath.Join(dir, ModelAliasThinkingLevelsSidecarFile)
	d, err := scionfs.Open(dir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		ApplyModelAliasThinkingLevelsSidecarError(entry, err, p)
		return
	}
	defer func() { _ = d.Close() }()

	data, err := d.ReadFile(ModelAliasThinkingLevelsSidecarFile)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		ApplyModelAliasThinkingLevelsSidecarError(entry, err, p)
		return
	}
	ApplyModelAliasThinkingLevelsSidecarBytes(entry, data, p)
}

// ApplyModelAliasThinkingLevelsSidecarFS is
// ApplyModelAliasThinkingLevelsSidecarDir for a bundle directory dir inside
// fsys (for example the embedded harnesses).
func ApplyModelAliasThinkingLevelsSidecarFS(entry *HarnessConfigEntry, fsys fs.FS, dir string) {
	p := path.Join(dir, ModelAliasThinkingLevelsSidecarFile)
	data, err := fs.ReadFile(fsys, p)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		ApplyModelAliasThinkingLevelsSidecarError(entry, err, p)
		return
	}
	ApplyModelAliasThinkingLevelsSidecarBytes(entry, data, p)
}

func applyModelAliasThinkingLevelsSidecarFromReader(entry *HarnessConfigEntry, read func(name string) ([]byte, error), where string) {
	data, err := read(ModelAliasThinkingLevelsSidecarFile)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		ApplyModelAliasThinkingLevelsSidecarError(entry, err, where)
		return
	}
	ApplyModelAliasThinkingLevelsSidecarBytes(entry, data, where)
}

func warnModelAliasThinkingLevelsSidecar(where string, err error) {
	if _, seen := invalidSidecarWarned.LoadOrStore(where+"\x00"+err.Error(), true); !seen {
		slog.Warn("ignoring invalid harness-config model-alias-thinking-levels.yaml; alias thinking levels not applied",
			"path", where, "error", err)
	}
}
