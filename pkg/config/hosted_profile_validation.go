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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ValidateNoUnconvertedHostedProfiles rejects unconverted hosted profile
// settings (active_profile, profiles, runtimes) in settings.yaml under dir
// when server.broker.instances is not configured. Missing settings files or
// files that already declare server.broker.instances return nil.
func ValidateNoUnconvertedHostedProfiles(dir string) error {
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, "settings.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	return checkUnconvertedHostedProfileMap(raw, path)
}

func checkUnconvertedHostedProfileMap(raw map[string]interface{}, path string) error {
	if len(raw) == 0 {
		return nil
	}
	if rawHasBrokerInstances(raw) {
		return nil
	}
	var found []string
	if ap, ok := raw["active_profile"].(string); ok && strings.TrimSpace(ap) != "" {
		found = append(found, "active_profile")
	}
	if hasNonEmptyMap(raw["profiles"]) {
		found = append(found, "profiles")
	}
	if hasNonEmptyMap(raw["runtimes"]) {
		found = append(found, "runtimes")
	}
	if len(found) == 0 {
		return nil
	}
	source := path
	if source == "" {
		source = "settings.yaml"
	}
	return fmt.Errorf("unconverted hosted profile settings (%s) in %s: hosted profiles and runtimes are retired; configure Runtime Brokers under server.broker.instances or run 'scion runtime-broker convert --plan' to migrate",
		strings.Join(found, ", "), source)
}

func rawHasBrokerInstances(raw map[string]interface{}) bool {
	srv, ok := raw["server"].(map[string]interface{})
	if !ok {
		return false
	}
	broker, ok := srv["broker"].(map[string]interface{})
	if !ok {
		return false
	}
	switch inst := broker["instances"].(type) {
	case []interface{}:
		return len(inst) > 0
	default:
		return false
	}
}

func hasNonEmptyMap(v interface{}) bool {
	m, ok := v.(map[string]interface{})
	return ok && len(m) > 0
}
