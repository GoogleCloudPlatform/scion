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

package api

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// ContextType identifies the source kind of a ContextItem.
type ContextType string

const (
	// ContextTypeText supplies inline text/markdown context.
	ContextTypeText ContextType = "text"
	// ContextTypeFile references a template-relative file or directory.
	ContextTypeFile ContextType = "file"
	// ContextTypeRuntime injects Scion-native runtime metadata (agent name,
	// project, template, harness-config).
	ContextTypeRuntime ContextType = "runtime"
)

const (
	// MaxContextItems bounds the number of declared context items after merge.
	MaxContextItems = 64
	// MaxContextNameLen bounds the length of ContextItem.Name.
	MaxContextNameLen = 128
	// MaxContextItemBytes bounds the size of a single context item's content.
	MaxContextItemBytes = 1 << 20 // 1 MiB
	// MaxContextTotalBytes bounds the combined size of all staged context items.
	MaxContextTotalBytes = 8 << 20 // 8 MiB
	// MaxContextMountFiles bounds the file count when mounting a directory context.
	MaxContextMountFiles = 1024
)

var contextNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// ContextItem declares an additional piece of context to merge across the
// template chain and inline config (GoogleCloudPlatform/scion#625).
//
// Items without MountPath are aggregated as XML-tagged <context name="...">
// blocks and appended to the agent's rendered instructions (preserving any
// repository AGENTS.md). Items with MountPath are staged into the agent home
// at MountPath, confined by pkg/agenthome.
type ContextItem struct {
	Name        string      `json:"name" yaml:"name" koanf:"name"`
	Description string      `json:"description,omitempty" yaml:"description,omitempty" koanf:"description"`
	Type        ContextType `json:"type" yaml:"type" koanf:"type"`
	// Text is inline content for Type == ContextTypeText.
	Text string `json:"text,omitempty" yaml:"text,omitempty" koanf:"text"`
	// Path is a template-relative file or directory for Type == ContextTypeFile.
	Path string `json:"path,omitempty" yaml:"path,omitempty" koanf:"path"`
	// MountPath is an optional agent-home-relative destination path.
	// When empty, content is aggregated into agent instructions.
	MountPath string `json:"mount_path,omitempty" yaml:"mount_path,omitempty" koanf:"mount_path"`
	// FileMode sets regular-file permission bits (e.g. 0o755) when MountPath
	// is specified. Special bits (setuid, setgid, sticky) are rejected.
	FileMode *uint32 `json:"file_mode,omitempty" yaml:"file_mode,omitempty" koanf:"file_mode"`
	// Optional skips resolution/staging errors for this item with a warning.
	Optional bool `json:"optional,omitempty" yaml:"optional,omitempty" koanf:"optional"`
	// Scope records where the item originated (e.g. "template", "inline").
	// Annotated by config.MergeScionConfig; used for provenance.
	Scope string `json:"scope,omitempty" yaml:"scope,omitempty" koanf:"scope"`
}

// ValidateContexts validates a slice of ContextItem entries.
func ValidateContexts(items []ContextItem) error {
	if len(items) > MaxContextItems {
		return fmt.Errorf("contexts: too many items (%d; max %d)", len(items), MaxContextItems)
	}
	seen := make(map[string]int, len(items))
	for i, item := range items {
		if err := item.Validate(); err != nil {
			return fmt.Errorf("contexts[%d]: %w", i, err)
		}
		key := NormalizeContextName(item.Name)
		if prev, dup := seen[key]; dup {
			return fmt.Errorf("contexts[%d]: duplicate name %q (already declared at contexts[%d])", i, item.Name, prev)
		}
		seen[key] = i
	}
	return nil
}

// Validate checks a single ContextItem's schema invariants.
func (c ContextItem) Validate() error {
	if c.Name == "" {
		return fmt.Errorf("missing required field: name")
	}
	if len(c.Name) > MaxContextNameLen {
		return fmt.Errorf("name %q exceeds max length of %d", c.Name, MaxContextNameLen)
	}
	if !contextNameRe.MatchString(c.Name) {
		return fmt.Errorf("invalid name %q (must match %s)", c.Name, contextNameRe.String())
	}

	switch c.Type {
	case ContextTypeText:
		if c.Text == "" {
			return fmt.Errorf("(%s): type %q requires text", c.Name, c.Type)
		}
		if c.Path != "" {
			return fmt.Errorf("(%s): type %q does not allow path", c.Name, c.Type)
		}
		if len(c.Text) > MaxContextItemBytes {
			return fmt.Errorf("(%s): text exceeds max size of %d bytes", c.Name, MaxContextItemBytes)
		}
	case ContextTypeFile:
		if c.Path == "" {
			return fmt.Errorf("(%s): type %q requires path", c.Name, c.Type)
		}
		if c.Text != "" {
			return fmt.Errorf("(%s): type %q does not allow text", c.Name, c.Type)
		}
		if err := validateSafeContextRelPath("path", c.Path); err != nil {
			return fmt.Errorf("(%s): %w", c.Name, err)
		}
	case ContextTypeRuntime:
		if c.Text != "" {
			return fmt.Errorf("(%s): type %q does not allow text", c.Name, c.Type)
		}
		if c.Path != "" {
			return fmt.Errorf("(%s): type %q does not allow path", c.Name, c.Type)
		}
		if c.MountPath != "" {
			return fmt.Errorf("(%s): type %q does not allow mount_path", c.Name, c.Type)
		}
	case "":
		return fmt.Errorf("(%s): missing required field: type", c.Name)
	default:
		return fmt.Errorf("(%s): unsupported type %q (supported: %q, %q, %q)",
			c.Name, c.Type, ContextTypeText, ContextTypeFile, ContextTypeRuntime)
	}

	if c.MountPath != "" {
		if err := validateSafeContextRelPath("mount_path", c.MountPath); err != nil {
			return fmt.Errorf("(%s): %w", c.Name, err)
		}
	}
	if c.FileMode != nil {
		if c.MountPath == "" {
			return fmt.Errorf("(%s): file_mode requires mount_path", c.Name)
		}
		if *c.FileMode > 0o777 {
			return fmt.Errorf("(%s): invalid file_mode %#o (special bits not allowed; must be <= 0777)", c.Name, *c.FileMode)
		}
	}
	return nil
}

// NormalizeContextName returns the canonical deduplication key for a context name.
func NormalizeContextName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// DedupeContextItems drops every entry whose normalized Name recurs later in
// items, so the last declaration wins and keeps its position in the final slice.
func DedupeContextItems(items []ContextItem) []ContextItem {
	if len(items) == 0 {
		return nil
	}
	last := make(map[string]int, len(items))
	for i, item := range items {
		last[NormalizeContextName(item.Name)] = i
	}
	out := make([]ContextItem, 0, len(last))
	for i, item := range items {
		if last[NormalizeContextName(item.Name)] == i {
			out = append(out, item)
		}
	}
	return out
}

// validateSafeContextRelPath ensures p is a clean, relative, slash-separated
// path with no traversal segments, drive letters, or backslashes.
func validateSafeContextRelPath(field, p string) error {
	if strings.ContainsRune(p, '\x00') {
		return fmt.Errorf("%s contains NUL byte", field)
	}
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%s must use forward slashes", field)
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("%s must be relative", field)
	}
	// Reject Windows drive-letter prefixes (e.g. "C:foo" or "C:/foo").
	if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return fmt.Errorf("%s must be relative", field)
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return fmt.Errorf("%s escapes its root directory", field)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return fmt.Errorf("%s escapes its root directory", field)
		}
	}
	return nil
}
