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

package experiments

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ParseSeedOverrides parses a comma-separated list of "name=bool" experiment
// override pairs (as supplied by SCION_SEED_SERVER_HUB_EXPERIMENTS).
//
// Whitespace around entries, names, and boolean values is trimmed, and empty
// comma-separated segments (such as a trailing comma) are ignored. Every
// non-empty entry must have the form "name=bool" where name matches
// NamePattern and bool parses with strconv.ParseBool. If the same experiment
// name appears more than once, the later entry wins.
//
// ParseSeedOverrides checks syntax only; call ValidateSeedOverrides to check
// names against a Registry.
func ParseSeedOverrides(raw string) (map[string]bool, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out map[string]bool
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, valStr, hasEq := strings.Cut(entry, "=")
		if !hasEq {
			return nil, fmt.Errorf("invalid experiment override %q: expected name=bool", entry)
		}
		name = strings.TrimSpace(name)
		valStr = strings.TrimSpace(valStr)
		if !ValidName(name) {
			return nil, fmt.Errorf("invalid experiment name %q: must match %s", name, NamePattern)
		}
		val, err := strconv.ParseBool(valStr)
		if err != nil {
			return nil, fmt.Errorf("experiment %q: invalid boolean value %q", name, valStr)
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[name] = val
	}
	return out, nil
}

// ValidateSeedOverrides validates a map of experiment overrides against reg
// (falling back to Default() when reg is nil).
//
// Any key that does not match NamePattern returns an error. Keys that match
// NamePattern but are not registered in reg (including retired experiments)
// are omitted from valid and returned in unknown (sorted) so callers can log
// a warning and skip them without breaking rolling upgrades.
func ValidateSeedOverrides(reg *Registry, overrides map[string]bool) (valid map[string]bool, unknown []string, err error) {
	if len(overrides) == 0 {
		return nil, nil, nil
	}
	if reg == nil {
		reg = Default()
	}
	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if !ValidName(name) {
			return nil, nil, fmt.Errorf("invalid experiment name %q: must match %s", name, NamePattern)
		}
		if _, ok := reg.Lookup(name); !ok {
			unknown = append(unknown, name)
			continue
		}
		if valid == nil {
			valid = make(map[string]bool)
		}
		valid[name] = overrides[name]
	}
	return valid, unknown, nil
}

// MergeSeedOverrides merges settings-file and environment-variable experiment
// overrides, with envOverrides taking precedence over yamlOverrides when both
// specify the same experiment name. Returns nil when both maps are empty.
func MergeSeedOverrides(yamlOverrides, envOverrides map[string]bool) map[string]bool {
	if len(yamlOverrides) == 0 && len(envOverrides) == 0 {
		return nil
	}
	out := make(map[string]bool, len(yamlOverrides)+len(envOverrides))
	for k, v := range yamlOverrides {
		out[k] = v
	}
	for k, v := range envOverrides {
		out[k] = v
	}
	return out
}
