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
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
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
	// ContextTypeGit clones an external Git repository (or subpath) into the
	// agent home at mount_path.
	ContextTypeGit ContextType = "git"
	// ContextTypeURL fetches content from an HTTPS URL.
	ContextTypeURL ContextType = "url"
)

const (
	// MaxContextItems bounds the number of declared context items after merge.
	MaxContextItems = 64
	// MaxContextNameLen bounds the length of ContextItem.Name.
	MaxContextNameLen = 128
	// MaxContextDescriptionLen bounds ContextItem.Description.
	MaxContextDescriptionLen = 1024
	// MaxContextPathLen bounds ContextItem.Path and ContextItem.MountPath.
	MaxContextPathLen = 1024
	// MaxContextRepositoryLen bounds a Git repository or URL source.
	MaxContextRepositoryLen = 2048
	// MaxContextItemBytes bounds the size of a single context item's content.
	MaxContextItemBytes = 1 << 20 // 1 MiB
	// MaxContextTotalBytes bounds the combined size of all staged context items.
	MaxContextTotalBytes = 8 << 20 // 8 MiB
	// MaxContextMountFiles bounds the file count when mounting a directory or repo.
	MaxContextMountFiles = 1024
	// MaxContextGitDepth bounds the explicit shallow clone depth.
	MaxContextGitDepth = 100
	// DefaultContextURLTimeout is the default HTTP timeout for URL contexts.
	DefaultContextURLTimeout = 30 * time.Second
	// MaxContextURLTimeout bounds the configurable HTTP timeout for URL contexts.
	MaxContextURLTimeout = 2 * time.Minute
	// MaxContextURLRedirects bounds HTTP redirects followed for URL contexts.
	MaxContextURLRedirects = 5
)

var (
	contextNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	scpGitURLRe   = regexp.MustCompile(`^[A-Za-z0-9._-]+@([A-Za-z0-9.-]+):[A-Za-z0-9._/-]+$`)
)

// ContextGit configures a git-sourced ContextItem.
// Authentication uses the host's configured Git credential helper / SSH agent;
// arbitrary raw token fields are intentionally excluded so templates do not
// introduce a competing secret channel.
type ContextGit struct {
	Repository        string `json:"repository" yaml:"repository" koanf:"repository"`
	Ref               string `json:"ref,omitempty" yaml:"ref,omitempty" koanf:"ref"`
	Subpath           string `json:"subpath,omitempty" yaml:"subpath,omitempty" koanf:"subpath"`
	Depth             int    `json:"depth,omitempty" yaml:"depth,omitempty" koanf:"depth"`
	RecurseSubmodules bool   `json:"recurse_submodules,omitempty" yaml:"recurse_submodules,omitempty" koanf:"recurse_submodules"`
}

// ContextURL configures an HTTPS-sourced ContextItem.
// Inline secret headers are intentionally excluded to avoid creating a second
// secret channel inside template YAML and agent config records.
type ContextURL struct {
	Source  string `json:"source" yaml:"source" koanf:"source"`
	Timeout string `json:"timeout,omitempty" yaml:"timeout,omitempty" koanf:"timeout"`
}

// ContextItem declares an additional piece of context to merge across the
// template chain and inline config (GoogleCloudPlatform/scion#625).
//
// Items without MountPath are aggregated as XML-tagged <context name="...">
// blocks and appended to the agent's rendered instructions (preserving any
// repository AGENTS.md). Items with MountPath are staged into the agent home
// at MountPath, confined by pkg/agenthome and tracked by a manifest for
// cleanup when removed.
type ContextItem struct {
	Name        string      `json:"name" yaml:"name" koanf:"name"`
	Description string      `json:"description,omitempty" yaml:"description,omitempty" koanf:"description"`
	Type        ContextType `json:"type,omitempty" yaml:"type,omitempty" koanf:"type"`
	// Text is inline content for Type == ContextTypeText.
	Text string `json:"text,omitempty" yaml:"text,omitempty" koanf:"text"`
	// Path is a template-relative file or directory for Type == ContextTypeFile.
	Path string `json:"path,omitempty" yaml:"path,omitempty" koanf:"path"`
	// Git configures Type == ContextTypeGit.
	Git *ContextGit `json:"git,omitempty" yaml:"git,omitempty" koanf:"git"`
	// URL configures Type == ContextTypeURL.
	URL *ContextURL `json:"url,omitempty" yaml:"url,omitempty" koanf:"url"`
	// MountPath is an optional agent-home-relative destination path.
	// Required for Type == ContextTypeGit. When empty for text/file/url,
	// content is aggregated into agent instructions.
	MountPath string `json:"mount_path,omitempty" yaml:"mount_path,omitempty" koanf:"mount_path"`
	// FileMode sets regular-file permission bits (e.g. 0o755) when MountPath
	// is specified. Special bits (setuid, setgid, sticky) are rejected.
	FileMode *uint32 `json:"file_mode,omitempty" yaml:"file_mode,omitempty" koanf:"file_mode"`
	// Optional skips resolution/staging errors for this item with a warning.
	Optional bool `json:"optional,omitempty" yaml:"optional,omitempty" koanf:"optional"`
	// Disabled suppresses an inherited context with the same Name after merge.
	Disabled bool `json:"disabled,omitempty" yaml:"disabled,omitempty" koanf:"disabled"`
	// Scope records where the item originated (e.g. "template", "inline").
	// Annotated by config.MergeScionConfig; used for provenance.
	Scope string `json:"scope,omitempty" yaml:"scope,omitempty" koanf:"scope"`
}

// ValidateContexts validates a slice of ContextItem entries.
func ValidateContexts(items []ContextItem) error {
	if len(items) > MaxContextItems {
		return fmt.Errorf("contexts: too many items (%d; max %d)", len(items), MaxContextItems)
	}
	seenNames := make(map[string]int, len(items))
	seenMounts := make(map[string]string, len(items))
	for i, item := range items {
		if err := item.Validate(); err != nil {
			return fmt.Errorf("contexts[%d]: %w", i, err)
		}
		nameKey := NormalizeContextName(item.Name)
		if prev, dup := seenNames[nameKey]; dup {
			return fmt.Errorf("contexts[%d]: duplicate name %q (already declared at contexts[%d])", i, item.Name, prev)
		}
		seenNames[nameKey] = i

		if item.Disabled || item.MountPath == "" {
			continue
		}
		mountKey := path.Clean(item.MountPath)
		for prevMount, prevName := range seenMounts {
			if mountKey == prevMount || strings.HasPrefix(mountKey, prevMount+"/") || strings.HasPrefix(prevMount, mountKey+"/") {
				return fmt.Errorf("contexts[%d]: (%s): mount_path %q overlaps mount_path %q used by %q", i, item.Name, mountKey, prevMount, prevName)
			}
		}
		seenMounts[mountKey] = item.Name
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
	if len(c.Description) > MaxContextDescriptionLen {
		return fmt.Errorf("description exceeds max length of %d", MaxContextDescriptionLen)
	}
	if c.Disabled {
		return nil
	}

	switch c.Type {
	case ContextTypeText:
		if c.Text == "" {
			return fmt.Errorf("(%s): type %q requires text", c.Name, c.Type)
		}
		if c.Path != "" || c.Git != nil || c.URL != nil {
			return fmt.Errorf("(%s): type %q only allows text", c.Name, c.Type)
		}
		if len(c.Text) > MaxContextItemBytes {
			return fmt.Errorf("(%s): text exceeds max size of %d bytes", c.Name, MaxContextItemBytes)
		}
	case ContextTypeFile:
		if c.Path == "" {
			return fmt.Errorf("(%s): type %q requires path", c.Name, c.Type)
		}
		if len(c.Path) > MaxContextPathLen {
			return fmt.Errorf("(%s): path exceeds max length of %d", c.Name, MaxContextPathLen)
		}
		if c.Text != "" || c.Git != nil || c.URL != nil {
			return fmt.Errorf("(%s): type %q only allows path", c.Name, c.Type)
		}
		if err := validateSafeContextRelPath("path", c.Path); err != nil {
			return fmt.Errorf("(%s): %w", c.Name, err)
		}
	case ContextTypeRuntime:
		if c.Text != "" || c.Path != "" || c.Git != nil || c.URL != nil {
			return fmt.Errorf("(%s): type %q does not allow source fields", c.Name, c.Type)
		}
		if c.MountPath != "" {
			return fmt.Errorf("(%s): type %q does not allow mount_path", c.Name, c.Type)
		}
	case ContextTypeGit:
		if c.Git == nil {
			return fmt.Errorf("(%s): type %q requires git", c.Name, c.Type)
		}
		if c.Text != "" || c.Path != "" || c.URL != nil {
			return fmt.Errorf("(%s): type %q only allows git", c.Name, c.Type)
		}
		if c.MountPath == "" {
			return fmt.Errorf("(%s): type %q requires mount_path", c.Name, c.Type)
		}
		if err := validateContextGit(c.Git); err != nil {
			return fmt.Errorf("(%s): %w", c.Name, err)
		}
	case ContextTypeURL:
		if c.URL == nil {
			return fmt.Errorf("(%s): type %q requires url", c.Name, c.Type)
		}
		if c.Text != "" || c.Path != "" || c.Git != nil {
			return fmt.Errorf("(%s): type %q only allows url", c.Name, c.Type)
		}
		if err := validateContextURL(c.URL); err != nil {
			return fmt.Errorf("(%s): %w", c.Name, err)
		}
	case "":
		return fmt.Errorf("(%s): missing required field: type", c.Name)
	default:
		return fmt.Errorf("(%s): unsupported type %q (supported: %q, %q, %q, %q, %q)",
			c.Name, c.Type, ContextTypeText, ContextTypeFile, ContextTypeRuntime, ContextTypeGit, ContextTypeURL)
	}

	if c.MountPath != "" {
		if len(c.MountPath) > MaxContextPathLen {
			return fmt.Errorf("(%s): mount_path exceeds max length of %d", c.Name, MaxContextPathLen)
		}
		if err := validateSafeContextRelPath("mount_path", c.MountPath); err != nil {
			return fmt.Errorf("(%s): %w", c.Name, err)
		}
	}
	if c.FileMode != nil {
		if c.MountPath == "" {
			return fmt.Errorf("(%s): file_mode requires mount_path", c.Name)
		}
		if *c.FileMode < 0 || *c.FileMode > 0o777 {
			return fmt.Errorf("(%s): invalid file_mode %#o (special bits not allowed; must be 0..0777)", c.Name, *c.FileMode)
		}
	}
	return nil
}

func validateContextGit(g *ContextGit) error {
	repo := strings.TrimSpace(g.Repository)
	if repo == "" {
		return fmt.Errorf("git.repository is required")
	}
	if len(repo) > MaxContextRepositoryLen {
		return fmt.Errorf("git.repository exceeds max length of %d", MaxContextRepositoryLen)
	}
	if strings.HasPrefix(repo, "-") {
		return fmt.Errorf("git.repository must not start with '-'")
	}
	if strings.ContainsAny(repo, "\x00 \t\r\n") {
		return fmt.Errorf("git.repository must not contain whitespace or NUL bytes")
	}
	if strings.Contains(repo, "://") {
		u, err := url.Parse(repo)
		if err != nil {
			return fmt.Errorf("invalid git.repository URL: %w", err)
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "git":
			if u.User != nil {
				return fmt.Errorf("git.repository must not embed credentials")
			}
		case "ssh":
			// A user is normal for ssh (git@host); the host check below is
			// what prevents the host being parsed as an ssh option.
			if u.User != nil {
				if _, hasPassword := u.User.Password(); hasPassword {
					return fmt.Errorf("git.repository must not embed credentials")
				}
			}
		default:
			return fmt.Errorf("git.repository scheme %q is not allowed (must be https, ssh, or git)", u.Scheme)
		}
		host := u.Hostname()
		if host == "" {
			return fmt.Errorf("git.repository URL must include host")
		}
		if strings.HasPrefix(host, "-") {
			return fmt.Errorf("git.repository host must not start with '-'")
		}
	} else {
		m := scpGitURLRe.FindStringSubmatch(repo)
		if m == nil {
			return fmt.Errorf("git.repository must be an https://, ssh://, git://, or SCP-style git URL")
		}
		if strings.HasPrefix(m[1], "-") {
			return fmt.Errorf("git.repository host must not start with '-'")
		}
	}

	if g.Ref != "" {
		if len(g.Ref) > MaxContextPathLen {
			return fmt.Errorf("git.ref exceeds max length of %d", MaxContextPathLen)
		}
		if strings.HasPrefix(g.Ref, "-") || strings.ContainsAny(g.Ref, "\x00 \t\r\n") || strings.Contains(g.Ref, "..") {
			return fmt.Errorf("invalid git.ref %q", g.Ref)
		}
	}
	if g.Subpath != "" {
		if len(g.Subpath) > MaxContextPathLen {
			return fmt.Errorf("git.subpath exceeds max length of %d", MaxContextPathLen)
		}
		if err := validateSafeContextRelPath("git.subpath", g.Subpath); err != nil {
			return err
		}
	}
	if g.Depth < 0 || g.Depth > MaxContextGitDepth {
		return fmt.Errorf("git.depth must be between 0 and %d", MaxContextGitDepth)
	}
	return nil
}

func validateContextURL(u *ContextURL) error {
	raw := strings.TrimSpace(u.Source)
	if raw == "" {
		return fmt.Errorf("url.source is required")
	}
	if len(raw) > MaxContextRepositoryLen {
		return fmt.Errorf("url.source exceeds max length of %d", MaxContextRepositoryLen)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid url.source: %w", err)
	}
	if strings.ToLower(parsed.Scheme) != "https" {
		return fmt.Errorf("url.source must use https scheme")
	}
	if parsed.Hostname() == "" {
		return fmt.Errorf("url.source must include host")
	}
	if strings.HasPrefix(parsed.Hostname(), "-") {
		return fmt.Errorf("url.source host must not start with '-'")
	}
	if parsed.User != nil {
		return fmt.Errorf("url.source must not embed credentials")
	}
	if u.Timeout != "" {
		d, err := ParseDuration(u.Timeout)
		if err != nil {
			return fmt.Errorf("url.timeout: %w", err)
		}
		if d <= 0 || d > MaxContextURLTimeout {
			return fmt.Errorf("url.timeout must be > 0 and <= %s", MaxContextURLTimeout)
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

// ValidateContextRelPath ensures p is a clean, relative, slash-separated path
// with no traversal segments, drive letters, or backslashes. It is used for
// context paths and for pruning the agent-writable context manifest.
func ValidateContextRelPath(field, p string) error {
	return validateSafeContextRelPath(field, p)
}

// validateSafeContextRelPath ensures p is a clean, relative, slash-separated
// path with no traversal segments, drive letters, or backslashes.
func validateSafeContextRelPath(field, p string) error {
	if p == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if strings.ContainsRune(p, '\x00') {
		return fmt.Errorf("%s contains NUL byte", field)
	}
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%s must use forward slashes", field)
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("%s must be relative", field)
	}
	// Reject traversal segments before cleaning, so "a/../b" is refused
	// rather than silently normalized to "b".
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("%s escapes its root directory", field)
		}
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
