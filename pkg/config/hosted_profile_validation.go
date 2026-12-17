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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// ValidateNoUnconvertedHostedProfiles rejects operator-customized hosted
// profile settings (active_profile, profiles, runtimes) in settings.yaml under
// dir when server.broker.instances is not configured. Missing settings files,
// files containing only shipped default entries (such as InitMachine-seeded
// settings.yaml), and files that already declare server.broker.instances return
// nil.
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
	if len(raw) == 0 || rawHasBrokerInstances(raw) {
		return nil
	}
	var vs VersionedSettings
	if err := yaml.Unmarshal(data, &vs); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	return checkUnconvertedHostedProfileSettings(&vs, raw, path)
}

func checkUnconvertedHostedProfileSettings(vs *VersionedSettings, raw map[string]interface{}, path string) error {
	if vs == nil {
		return nil
	}
	defaults := shippedHostedDefaults()

	rawProfiles, _ := raw["profiles"].(map[string]interface{})
	hasCustomProfiles := false
	for name, p := range vs.Profiles {
		if !isShippedDefaultProfileEntry(defaults, name, p) || rawEntryHasUnexpectedKeys(rawProfiles[name], "runtime") {
			hasCustomProfiles = true
			break
		}
	}

	rawRuntimes, _ := raw["runtimes"].(map[string]interface{})
	hasCustomRuntimes := false
	for name, rt := range vs.Runtimes {
		if !isShippedDefaultRuntimeEntry(defaults, name, rt) || rawEntryHasUnexpectedKeys(rawRuntimes[name], "type", "host", "context", "namespace") {
			hasCustomRuntimes = true
			break
		}
	}

	var found []string
	if ap := strings.TrimSpace(vs.ActiveProfile); ap != "" {
		if !defaults.activeProfiles[ap] || hasCustomProfiles || hasCustomRuntimes {
			found = append(found, "active_profile")
		}
	}
	if hasCustomProfiles {
		found = append(found, "profiles")
	}
	if hasCustomRuntimes {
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

type hostedDefaultsCatalog struct {
	activeProfiles map[string]bool
	profiles       map[string][]V1ProfileConfig
	runtimes       map[string][]V1RuntimeConfig
}

var (
	shippedHostedDefaultsOnce sync.Once
	shippedHostedDefaultsVal  *hostedDefaultsCatalog
)

func shippedHostedDefaults() *hostedDefaultsCatalog {
	shippedHostedDefaultsOnce.Do(func() {
		cat := &hostedDefaultsCatalog{
			activeProfiles: map[string]bool{},
			profiles:       map[string][]V1ProfileConfig{},
			runtimes:       map[string][]V1RuntimeConfig{},
		}
		for _, templatePath := range []string{
			"embeds/default_settings.yaml",
			"embeds/default_settings_cloudrun_sandbox.yaml",
		} {
			data, err := EmbedsFS.ReadFile(templatePath)
			if err != nil {
				continue
			}
			var vs VersionedSettings
			if err := yaml.Unmarshal(data, &vs); err != nil {
				continue
			}
			if ap := strings.TrimSpace(vs.ActiveProfile); ap != "" {
				cat.activeProfiles[ap] = true
			}
			for name, p := range vs.Profiles {
				cat.profiles[name] = append(cat.profiles[name], p)
			}
			for name, rt := range vs.Runtimes {
				cat.runtimes[name] = append(cat.runtimes[name], rt)
			}
		}
		// InitMachine adjusts profiles.local.runtime to the detected local
		// runtime ("docker", "podman", or "container") on workstation hosts.
		for _, rt := range []string{"docker", "podman", "container"} {
			cat.profiles["local"] = append(cat.profiles["local"], V1ProfileConfig{Runtime: rt})
		}
		shippedHostedDefaultsVal = cat
	})
	return shippedHostedDefaultsVal
}

func isShippedDefaultProfileEntry(defaults *hostedDefaultsCatalog, name string, p V1ProfileConfig) bool {
	if IsShippedDefaultProfile(name, p) {
		return true
	}
	pj, err := json.Marshal(p)
	if err != nil {
		return false
	}
	for _, candidate := range defaults.profiles[name] {
		cj, err := json.Marshal(candidate)
		if err == nil && bytes.Equal(cj, pj) {
			return true
		}
	}
	return false
}

func isShippedDefaultRuntimeEntry(defaults *hostedDefaultsCatalog, name string, rt V1RuntimeConfig) bool {
	rj, err := json.Marshal(rt)
	if err != nil {
		return false
	}
	for _, candidate := range defaults.runtimes[name] {
		cj, err := json.Marshal(candidate)
		if err == nil && bytes.Equal(cj, rj) {
			return true
		}
	}
	return false
}

func rawEntryHasUnexpectedKeys(entry interface{}, allowed ...string) bool {
	m, ok := entry.(map[string]interface{})
	if !ok {
		return false
	}
	allowSet := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		allowSet[k] = true
	}
	for k, v := range m {
		if !allowSet[k] && v != nil {
			return true
		}
	}
	return false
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
