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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"gopkg.in/yaml.v3"
)

// WriteTemplate creates a scion template directory from an ImportedAgent.
// For scion-format templates, it performs a direct copy. For harness-specific
// formats, it seeds the base agnostic template, then overwrites the instruction
// file with the imported system prompt and updates scion-agent.yaml with the
// model from the import.
// Returns the path to the created template directory.
func WriteTemplate(agent *ImportedAgent, templatesDir string, force bool) (string, error) {
	if agent == nil {
		return "", fmt.Errorf("imported agent cannot be nil")
	}
	if agent.ParseError != nil {
		return "", agent.ParseError
	}

	// Names come from imported metadata or --name. Validate before any writes
	// or removals, including the scion-format copy path.
	if !filepath.IsLocal(agent.Name) || agent.Name == "." || strings.ContainsAny(agent.Name, "/\\\x00") {
		return "", fmt.Errorf("invalid template name %q: must be a single directory name", agent.Name)
	}

	templateDir := filepath.Join(templatesDir, agent.Name)

	// Scion-format templates are copied directly
	if agent.ScionFormat && agent.SourcePath != "" {
		return CopyScionTemplate(agent.SourcePath, templateDir, force)
	}

	rootDir, err := openCreateTemplatesRoot(templatesDir)
	if err != nil {
		return "", fmt.Errorf("failed to open templates directory: %w", err)
	}
	defer func() { _ = rootDir.Close() }()

	// Check if template already exists (without following symlinks)
	exists, err := rootDir.Exists(agent.Name)
	if err != nil {
		return "", fmt.Errorf("failed to check template directory: %w", err)
	}
	if !force && exists {
		return "", fmt.Errorf("template '%s' already exists at %s (use --force to overwrite)", agent.Name, templateDir)
	}

	// If force and exists, remove existing safely without descending into symlinks
	if force && exists {
		if err := rootDir.RemoveAll(agent.Name); err != nil {
			return "", fmt.Errorf("failed to remove existing template directory: %w", err)
		}
	}

	// Seed the base agnostic template
	if err := config.SeedAgnosticTemplate(templateDir, true); err != nil {
		return "", fmt.Errorf("failed to seed template directory: %w", err)
	}

	tplDir, err := rootDir.OpenDir(agent.Name)
	if err != nil {
		return "", fmt.Errorf("failed to open created template directory: %w", err)
	}
	defer func() { _ = tplDir.Close() }()

	// Overwrite the instruction file with the imported system prompt
	if agent.SystemPrompt != "" {
		instructionRel := getInstructionFileRel(agent.Harness)
		if instructionRel != "" {
			if err := tplDir.MkdirAll(path.Dir(instructionRel), 0o755); err != nil {
				return "", fmt.Errorf("failed to create instruction directory: %w", err)
			}
			if err := tplDir.WriteFileAtomic(instructionRel, []byte(agent.SystemPrompt+"\n"), 0o644); err != nil {
				return "", fmt.Errorf("failed to write instruction file: %w", err)
			}
		}
	}

	// Update scion-agent.yaml with model and default_harness_config
	if agent.Model != "" || agent.Harness != "" {
		if err := updateScionAgentConfig(tplDir, agent); err != nil {
			return "", fmt.Errorf("failed to update scion-agent.yaml: %w", err)
		}
	}

	return templateDir, nil
}

func openCreateTemplatesRoot(dirPath string) (*scionfs.Dir, error) {
	opts := scionfs.Options{Policy: scionfs.PolicyProjectReadOnly}
	clean := filepath.Clean(dirPath)
	if d, err := scionfs.Open(clean, opts); err == nil {
		return d, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var missing []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			return nil, fmt.Errorf("cannot locate existing ancestor for %s", dirPath)
		}
		missing = append([]string{base}, missing...)
		cur = parent
		info, err := os.Lstat(cur)
		if err == nil {
			if scionfs.IsSymlinkOrReparse(info.Mode()) {
				return nil, fmt.Errorf("%w: %s", scionfs.ErrSymlink, cur)
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("%w: %s", scionfs.ErrNotDirectory, cur)
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return scionfs.OpenCreate(cur, path.Join(missing...), 0o755, opts)
}

// getInstructionFileRel returns the slash-separated relative path to the
// harness instruction file within a template directory.
func getInstructionFileRel(harnessName string) string {
	switch harnessName {
	case "claude":
		return "home/.claude/CLAUDE.md"
	case "gemini":
		return "home/.gemini/GEMINI.md"
	default:
		return ""
	}
}

// updateScionAgentConfig reads the existing scion-agent.yaml, updates the model
// and default_harness_config fields, and writes it back atomically.
func updateScionAgentConfig(tplDir *scionfs.Dir, agent *ImportedAgent) error {
	data, err := tplDir.ReadFile("scion-agent.yaml")
	if err != nil {
		return err
	}

	var cfg api.ScionConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return err
	}

	if agent.Model != "" {
		cfg.Model = agent.Model
	}
	if agent.Harness != "" {
		// Map config-file dialect names to harness identifiers. The dialect names
		// ("claude", "gemini") are on-disk path conventions (.claude/, .gemini/) and
		// must not be renamed. The harness identifiers are the runtime names under
		// harnesses/ that DefaultHarnessConfig expects.
		harnessID := agent.Harness
		switch agent.Harness {
		case "gemini":
			harnessID = "gemini-cli"
			// "claude" maps to "claude" — no translation needed.
		}
		cfg.DefaultHarnessConfig = harnessID
	}

	out, err := yaml.Marshal(&cfg)
	if err != nil {
		return err
	}

	return tplDir.WriteFileAtomic("scion-agent.yaml", out, 0o644)
}
