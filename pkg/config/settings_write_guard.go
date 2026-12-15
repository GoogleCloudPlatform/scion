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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// ErrInvalidSettingsKeys is returned when a settings-file write would
// introduce one or more keys that settings-v1.schema.json rejects
// (additionalProperties: false).
var ErrInvalidSettingsKeys = errors.New("settings file contains invalid keys")

var compiledSettingsV1Schema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	schemaPath := settingsSchemaFiles["1"]
	schemaData, err := schemasFS.ReadFile(schemaPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read embedded schema: %w", err)
	}
	var schemaObj interface{}
	if err := json.Unmarshal(schemaData, &schemaObj); err != nil {
		return nil, fmt.Errorf("failed to parse embedded schema: %w", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(schemaPath, schemaObj); err != nil {
		return nil, fmt.Errorf("failed to add schema resource: %w", err)
	}
	schema, err := compiler.Compile(schemaPath)
	if err != nil {
		return nil, fmt.Errorf("failed to compile schema: %w", err)
	}
	return schema, nil
})

// invalidSettingsKeysV1 returns the sorted dotted paths of every key in data
// that violates additionalProperties: false in settings-v1.schema.json.
// Unparseable or non-object data returns nil.
func invalidSettingsKeysV1(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	var raw interface{}
	if err := unmarshalSettingsYAML(data, &raw); err != nil || raw == nil {
		return nil
	}
	schema, err := compiledSettingsV1Schema()
	if err != nil {
		return nil
	}
	valErr := schema.Validate(convertYAMLToJSON(raw))
	if valErr == nil {
		return nil
	}
	vErr, ok := valErr.(*jsonschema.ValidationError)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	collectAdditionalPropertyKeys(vErr.DetailedOutput(), seen)
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func collectAdditionalPropertyKeys(unit *jsonschema.OutputUnit, out map[string]bool) {
	if unit.Error != nil {
		if ap, ok := unit.Error.Kind.(*kind.AdditionalProperties); ok {
			prefix := strings.TrimPrefix(unit.InstanceLocation, "/")
			prefix = strings.ReplaceAll(prefix, "/", ".")
			for _, prop := range ap.Properties {
				if prefix != "" {
					out[prefix+"."+prop] = true
				} else {
					out[prop] = true
				}
			}
		}
	}
	for i := range unit.Errors {
		collectAdditionalPropertyKeys(&unit.Errors[i], out)
	}
}

// guardSettingsFileWriteAgainst refuses a v1 settings file write that
// introduces any key rejected by settings-v1.schema.json
// (additionalProperties: false) that was not already present in existing.
// Pre-existing hand-edited stray keys survive unrelated edits, while any
// write attempting to introduce a new invalid key is rejected before disk I/O.
func guardSettingsFileWriteAgainst(existing, data []byte) error {
	if version, _ := DetectSettingsFormat(data); version != "1" {
		return nil
	}
	newInvalid := invalidSettingsKeysV1(data)
	if len(newInvalid) == 0 {
		return nil
	}
	existingSet := map[string]bool{}
	for _, k := range invalidSettingsKeysV1(existing) {
		existingSet[k] = true
	}
	var introduced []string
	for _, k := range newInvalid {
		if !existingSet[k] {
			introduced = append(introduced, k)
		}
	}
	if len(introduced) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidSettingsKeys, strings.Join(introduced, ", "))
}

// guardSettingsFileWriteWithReader runs guardSettingsFileWriteAgainst, calling
// readExisting only when data actually contains invalid keys.
func guardSettingsFileWriteWithReader(data []byte, readExisting func() []byte) error {
	if version, _ := DetectSettingsFormat(data); version != "1" {
		return nil
	}
	if len(invalidSettingsKeysV1(data)) == 0 {
		return nil
	}
	var existing []byte
	if readExisting != nil {
		existing = readExisting()
	}
	return guardSettingsFileWriteAgainst(existing, data)
}

// readExistingSettingsForGuard reads the current settings file at target (or
// another settings file in target's directory when migrating from e.g.
// settings.json to settings.yaml). Errors are ignored because a missing or
// unreadable existing file simply means no pre-existing keys are grandfathered.
func readExistingSettingsForGuard(target string) []byte {
	if b, err := os.ReadFile(target); err == nil {
		return b
	}
	if alt := GetSettingsPath(filepath.Dir(target)); alt != "" && alt != target {
		if b, err := os.ReadFile(alt); err == nil {
			return b
		}
	}
	return nil
}
