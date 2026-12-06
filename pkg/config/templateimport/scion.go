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

package templateimport

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"gopkg.in/yaml.v3"
)

const scionConfigFile = "scion-agent.yaml"

// IsScionTemplate returns true if the directory contains a scion-agent.yaml file,
// indicating it is a native scion template.
func IsScionTemplate(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, scionConfigFile))
	return err == nil && !info.IsDir()
}

// IsScionTemplatesDir returns true if the directory contains subdirectories
// that are scion templates (i.e., contain scion-agent.yaml).
func IsScionTemplatesDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && IsScionTemplate(filepath.Join(dir, e.Name())) {
			return true
		}
	}
	return false
}

// DiscoverScionTemplates scans a directory for scion-format template subdirectories.
// Each subdirectory containing scion-agent.yaml is treated as a template.
func DiscoverScionTemplates(dir string) ([]*ImportedAgent, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	var agents []*ImportedAgent
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		templateDir := filepath.Join(dir, e.Name())
		if !IsScionTemplate(templateDir) {
			continue
		}

		agent, err := parseScionTemplate(templateDir, e.Name())
		if err != nil {
			agents = append(agents, &ImportedAgent{
				Name:        e.Name(),
				SourcePath:  templateDir,
				ScionFormat: true,
				ParseError:  err,
			})
			continue
		}
		agents = append(agents, agent)
	}
	return agents, nil
}

// ParseScionTemplate reads a single scion-format template directory and returns
// an ImportedAgent with metadata from scion-agent.yaml.
func ParseScionTemplate(dir string) (*ImportedAgent, error) {
	return parseScionTemplate(dir, filepath.Base(dir))
}

// scionTemplateConfig extends ScionConfig with the description field that is
// present in scion-agent.yaml but not mapped in the API struct.
type scionTemplateConfig struct {
	api.ScionConfig `yaml:",inline"`
	Description     string `yaml:"description"`
}

func parseScionTemplate(dir, name string) (*ImportedAgent, error) {
	configPath := filepath.Join(dir, scionConfigFile)
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", scionConfigFile, err)
	}

	var cfg scionTemplateConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", scionConfigFile, err)
	}

	harness := cfg.DefaultHarnessConfig
	if harness == "" {
		harness = cfg.Harness
	}
	if harness == "" {
		harness = "scion"
	}

	description := cfg.Description
	if description == "" {
		description = "Scion template"
	}

	return &ImportedAgent{
		Name:        name,
		Description: description,
		Harness:     harness,
		Model:       cfg.Model,
		SourcePath:  dir,
		ScionFormat: true,
	}, nil
}

// ValidateScionTemplateConfig validates the effective agent config file
// (scion-agent.yaml -> .yml -> .json) in dir with
// config.ValidateTemplateAgentConfig and returns human-readable warnings when
// the file is invalid or cannot be parsed. Returns nil when valid or absent.
func ValidateScionTemplateConfig(dir, templateName string) []string {
	for _, name := range []string{"scion-agent.yaml", "scion-agent.yml", "scion-agent.json"} {
		p := filepath.Join(dir, name)
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return []string{fmt.Sprintf("template %s: agent config %s is invalid: %v", templateName, name, err)}
		}
		findings, err := config.ValidateTemplateAgentConfig(name, data)
		if err != nil {
			return []string{fmt.Sprintf("template %s: agent config %s is invalid: %v", templateName, name, err)}
		}
		var warnings []string
		if len(findings) > 0 {
			warnings = append(warnings, config.FormatAgentConfigValidationError(templateName, name, findings))
		}
		for _, w := range config.TemplateAgentConfigWarnings(name, data) {
			warnings = append(warnings, fmt.Sprintf("template %s: agent config %s: %s", templateName, name, w))
		}
		return warnings
	}
	return nil
}

// CopyScionTemplate copies a scion template directory tree to the destination
// through pkg/scionfs, refusing symlinks and hard-linked files and never
// descending into symlinked destination directories on force overwrite.
func CopyScionTemplate(srcDir, destDir string, force bool) (string, error) {
	srcHandle, err := scionfs.Open(srcDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return "", fmt.Errorf("failed to open source template: %w", err)
	}
	defer func() { _ = srcHandle.Close() }()

	cleanDest := filepath.Clean(destDir)
	destBase := filepath.Base(cleanDest)
	if destBase == "" || destBase == "." || destBase == ".." || destBase == string(filepath.Separator) {
		return "", fmt.Errorf("invalid destination template path: %s", destDir)
	}

	destRoot, err := openCreateTemplatesRoot(filepath.Dir(cleanDest))
	if err != nil {
		return "", fmt.Errorf("failed to open destination templates directory: %w", err)
	}
	defer func() { _ = destRoot.Close() }()

	exists, err := destRoot.Exists(destBase)
	if err != nil {
		return "", fmt.Errorf("failed to check destination template: %w", err)
	}
	if !force && exists {
		return "", fmt.Errorf("template '%s' already exists at %s (use --force to overwrite)", destBase, destDir)
	}

	if force && exists {
		// Check the source before removing the destination. Different path
		// spellings or symlinked parents can refer to the same directory.
		srcInfo, err := srcHandle.Lstat(".")
		if err != nil {
			return "", fmt.Errorf("failed to stat source template: %w", err)
		}
		if destInfo, err := destRoot.Lstat(destBase); err == nil && scionfs.SameFile(srcInfo, destInfo) {
			return "", fmt.Errorf("source and destination are the same template directory: %s", srcDir)
		}
		if err := destRoot.RemoveAll(destBase); err != nil {
			return "", fmt.Errorf("failed to remove existing template directory: %w", err)
		}
	}

	if err := destRoot.MkdirAll(destBase, 0o755); err != nil {
		return "", fmt.Errorf("failed to create template directory: %w", err)
	}
	destHandle, err := destRoot.OpenDir(destBase)
	if err != nil {
		_ = destRoot.RemoveAll(destBase)
		return "", fmt.Errorf("failed to open template directory: %w", err)
	}

	copyErr := copyDir(srcHandle, destHandle)
	closeErr := destHandle.Close()
	if copyErr != nil {
		_ = destRoot.RemoveAll(destBase)
		return "", fmt.Errorf("failed to copy template: %w", copyErr)
	}
	if closeErr != nil {
		_ = destRoot.RemoveAll(destBase)
		return "", fmt.Errorf("failed to close template directory: %w", closeErr)
	}

	return destDir, nil
}

// copyDir recursively copies a directory tree through anchored scionfs handles,
// refusing symlinks, non-regular files, and hard-linked files.
func copyDir(src, dst *scionfs.Dir) error {
	return src.WalkDir(".", scionfs.WalkOptions{RefuseSymlinks: true}, func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			return dst.MkdirAll(rel, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%w: %s", scionfs.ErrNotRegular, rel)
		}
		return copyFile(src, dst, rel, d)
	})
}

// copyFile copies a single regular file through anchored scionfs handles,
// preserving file permissions.
func copyFile(src, dst *scionfs.Dir, rel string, d fs.DirEntry) error {
	data, err := src.ReadFile(rel)
	if err != nil {
		return err
	}
	perm := fs.FileMode(0o644)
	if info, iErr := d.Info(); iErr == nil && info.Mode().Perm() != 0 {
		perm = info.Mode().Perm()
	}
	return dst.WriteFileAtomic(rel, data, perm)
}
