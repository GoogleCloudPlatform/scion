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
	"fmt"
	"time"
)

const (
	// DefaultProjectBundleImportTimeoutHosted is the default wall-clock timeout
	// for project template bundle imports on hosted Hubs.
	DefaultProjectBundleImportTimeoutHosted = 2 * time.Minute

	// DefaultProjectBundleImportTimeoutWorkstation is the default wall-clock
	// timeout for project template bundle imports on workstation Hubs.
	DefaultProjectBundleImportTimeoutWorkstation = 5 * time.Minute

	// MaxProjectBundleImportTimeout is the upper bound for server.hub.project_bundles.import_timeout.
	MaxProjectBundleImportTimeout = 30 * time.Minute
)

// HubProjectBundlesConfig holds Hub-configurable size, count, and timeout
// limits for project template bundle export and import (server.hub.project_bundles
// / server.hub.projectBundles). Zero values fall back to HostedLimits() or
// WorkstationLimits() depending on Hub mode.
type HubProjectBundlesConfig struct {
	MaxCompressedBytes        int64  `json:"maxCompressedBytes,omitempty" yaml:"maxCompressedBytes,omitempty" koanf:"maxCompressedBytes"`
	MaxUnpackedBytes          int64  `json:"maxUnpackedBytes,omitempty" yaml:"maxUnpackedBytes,omitempty" koanf:"maxUnpackedBytes"`
	MaxFiles                  int    `json:"maxFiles,omitempty" yaml:"maxFiles,omitempty" koanf:"maxFiles"`
	MaxPathBytes              int    `json:"maxPathBytes,omitempty" yaml:"maxPathBytes,omitempty" koanf:"maxPathBytes"`
	MaxManifestBytes          int64  `json:"maxManifestBytes,omitempty" yaml:"maxManifestBytes,omitempty" koanf:"maxManifestBytes"`
	MaxYAMLNodes              int    `json:"maxYAMLNodes,omitempty" yaml:"maxYAMLNodes,omitempty" koanf:"maxYAMLNodes"`
	MaxYAMLDepth              int    `json:"maxYAMLDepth,omitempty" yaml:"maxYAMLDepth,omitempty" koanf:"maxYAMLDepth"`
	MaxTemplateFileBytes      int64  `json:"maxTemplateFileBytes,omitempty" yaml:"maxTemplateFileBytes,omitempty" koanf:"maxTemplateFileBytes"`
	MaxHarnessConfigFileBytes int64  `json:"maxHarnessConfigFileBytes,omitempty" yaml:"maxHarnessConfigFileBytes,omitempty" koanf:"maxHarnessConfigFileBytes"`
	MaxSkillFileBytes         int64  `json:"maxSkillFileBytes,omitempty" yaml:"maxSkillFileBytes,omitempty" koanf:"maxSkillFileBytes"`
	MaxHookFileBytes          int64  `json:"maxHookFileBytes,omitempty" yaml:"maxHookFileBytes,omitempty" koanf:"maxHookFileBytes"`
	MaxReadmeBytes            int64  `json:"maxReadmeBytes,omitempty" yaml:"maxReadmeBytes,omitempty" koanf:"maxReadmeBytes"`
	MaxTemplates              int    `json:"maxTemplates,omitempty" yaml:"maxTemplates,omitempty" koanf:"maxTemplates"`
	MaxHarnessConfigs         int    `json:"maxHarnessConfigs,omitempty" yaml:"maxHarnessConfigs,omitempty" koanf:"maxHarnessConfigs"`
	MaxSkills                 int    `json:"maxSkills,omitempty" yaml:"maxSkills,omitempty" koanf:"maxSkills"`
	MaxEnvVars                int    `json:"maxEnvVars,omitempty" yaml:"maxEnvVars,omitempty" koanf:"maxEnvVars"`
	ImportTimeout             string `json:"importTimeout,omitempty" yaml:"importTimeout,omitempty" koanf:"importTimeout"`
}

// IsZero reports whether no project bundle limit is configured.
func (c HubProjectBundlesConfig) IsZero() bool { return c == HubProjectBundlesConfig{} }

// EffectiveImportTimeout returns the configured ImportTimeout, or the default
// for hosted (2m) or workstation (5m) mode when unset.
func (c HubProjectBundlesConfig) EffectiveImportTimeout(workstation bool) (time.Duration, error) {
	if c.ImportTimeout == "" {
		if workstation {
			return DefaultProjectBundleImportTimeoutWorkstation, nil
		}
		return DefaultProjectBundleImportTimeoutHosted, nil
	}
	d, err := time.ParseDuration(c.ImportTimeout)
	if err != nil {
		return 0, fmt.Errorf("invalid server.hub.project_bundles.import_timeout %q: %w", c.ImportTimeout, err)
	}
	if d <= 0 || d > MaxProjectBundleImportTimeout {
		return 0, fmt.Errorf("invalid server.hub.project_bundles.import_timeout %q: must be > 0s and at most %s", c.ImportTimeout, MaxProjectBundleImportTimeout)
	}
	return d, nil
}

// Validate checks every configured project bundle limit.
func (c HubProjectBundlesConfig) Validate() error {
	for _, f := range []struct {
		key string
		v   int64
	}{
		{"max_compressed_bytes", c.MaxCompressedBytes},
		{"max_unpacked_bytes", c.MaxUnpackedBytes},
		{"max_files", int64(c.MaxFiles)},
		{"max_path_bytes", int64(c.MaxPathBytes)},
		{"max_manifest_bytes", c.MaxManifestBytes},
		{"max_yaml_nodes", int64(c.MaxYAMLNodes)},
		{"max_yaml_depth", int64(c.MaxYAMLDepth)},
		{"max_template_file_bytes", c.MaxTemplateFileBytes},
		{"max_harness_config_file_bytes", c.MaxHarnessConfigFileBytes},
		{"max_skill_file_bytes", c.MaxSkillFileBytes},
		{"max_hook_file_bytes", c.MaxHookFileBytes},
		{"max_readme_bytes", c.MaxReadmeBytes},
		{"max_templates", int64(c.MaxTemplates)},
		{"max_harness_configs", int64(c.MaxHarnessConfigs)},
		{"max_skills", int64(c.MaxSkills)},
		{"max_env_vars", int64(c.MaxEnvVars)},
	} {
		if f.v < 0 {
			return fmt.Errorf("invalid server.hub.project_bundles.%s %d: must not be negative", f.key, f.v)
		}
	}
	if c.ImportTimeout != "" {
		if _, err := c.EffectiveImportTimeout(false); err != nil {
			return err
		}
	}
	return nil
}
