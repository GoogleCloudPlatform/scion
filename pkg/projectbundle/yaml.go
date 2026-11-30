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

package projectbundle

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"gopkg.in/yaml.v3"
)

var allowedYAMLTags = map[string]bool{
	"":            true,
	"!!map":       true,
	"!!seq":       true,
	"!!str":       true,
	"!!int":       true,
	"!!float":     true,
	"!!bool":      true,
	"!!null":      true,
	"!!timestamp": true,
}

// DecodeManifest parses and validates raw scion-project.yaml bytes under
// strict security rules: size cap, single document, no anchors/aliases/merge
// keys/custom tags, bounded node count and depth, known apiVersion, strict
// KnownFields(true) decoding, and field/path validation.
func DecodeManifest(data []byte, limits Limits) (*Manifest, error) {
	l := limits.withDefaults()
	if int64(len(data)) > l.MaxManifestBytes {
		return nil, newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest exceeds limit of %d bytes", l.MaxManifestBytes), nil)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "manifest is empty", nil)
	}

	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "invalid YAML syntax", err)
	}
	// Reject multi-document streams.
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "manifest must be a single YAML document", err)
	}

	// Walk AST to enforce node count, depth, and forbid anchors/aliases/merges/custom tags.
	nodeCount := 0
	if err := validateYAMLNode(&doc, 0, &nodeCount, l); err != nil {
		return nil, err
	}

	// Check apiVersion before strict KnownFields decode so an unknown
	// apiVersion always reports unsupported_bundle_version (with minScionVersion
	// when present) rather than failing on unknown fields.
	apiVer, minVer := extractManifestHeader(&doc)
	if apiVer == "" {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "manifest is missing required field apiVersion", nil)
	}
	if !IsSupportedVersion(apiVer) {
		msg := fmt.Sprintf("unsupported bundle apiVersion %q (supported: %s)", apiVer, strings.Join(SupportedVersions, ", "))
		if minVer != "" {
			msg += fmt.Sprintf("; requires Scion >= %s", minVer)
		}
		err := newError(ErrCodeUnsupportedVersion, ManifestFilename, msg, nil)
		err.Details = map[string]any{
			"apiVersion":        apiVer,
			"supportedVersions": SupportedVersions,
		}
		if minVer != "" {
			err.Details["minScionVersion"] = minVer
		}
		return nil, err
	}

	// Strict decode into Manifest.
	var m Manifest
	strictDec := yaml.NewDecoder(bytes.NewReader(data))
	strictDec.KnownFields(true)
	if err := strictDec.Decode(&m); err != nil {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "manifest decode failed: "+sanitizeYAMLError(err), err)
	}

	if err := validateManifest(&m, l); err != nil {
		return nil, err
	}
	return &m, nil
}

func validateYAMLNode(n *yaml.Node, depth int, count *int, l Limits) error {
	if n == nil {
		return nil
	}
	*count++
	if *count > l.MaxYAMLNodes {
		return newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest exceeds maximum YAML node count (%d)", l.MaxYAMLNodes), nil)
	}
	if depth > l.MaxYAMLDepth {
		return newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest exceeds maximum YAML nesting depth (%d)", l.MaxYAMLDepth), nil)
	}
	if n.Anchor != "" {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "YAML anchors are not allowed in manifest", nil)
	}
	if n.Kind == yaml.AliasNode {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "YAML aliases are not allowed in manifest", nil)
	}
	if n.Tag == "!!merge" {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "YAML merge keys are not allowed in manifest", nil)
	}
	if !allowedYAMLTags[n.Tag] {
		return newError(ErrCodeInvalidBundle, ManifestFilename,
			fmt.Sprintf("custom or unsupported YAML tag %q is not allowed in manifest", n.Tag), nil)
	}

	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			v := n.Content[i+1]
			if k.Tag == "!!merge" || (k.Kind == yaml.ScalarNode && k.Value == "<<" && k.Style == 0) {
				return newError(ErrCodeInvalidBundle, ManifestFilename, "YAML merge keys are not allowed in manifest", nil)
			}
			if err := validateYAMLNode(k, depth+1, count, l); err != nil {
				return err
			}
			if err := validateYAMLNode(v, depth+1, count, l); err != nil {
				return err
			}
		}
		return nil
	}

	nextDepth := depth + 1
	if n.Kind == yaml.DocumentNode {
		nextDepth = depth
	}
	for _, child := range n.Content {
		if err := validateYAMLNode(child, nextDepth, count, l); err != nil {
			return err
		}
	}
	return nil
}

// extractManifestHeader reads top-level apiVersion and requirements.minScionVersion
// directly from the parsed YAML AST.
func extractManifestHeader(doc *yaml.Node) (apiVersion, minScionVersion string) {
	if doc == nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return "", ""
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return "", ""
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k := root.Content[i]
		v := root.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			continue
		}
		switch k.Value {
		case "apiVersion":
			if v.Kind == yaml.ScalarNode {
				apiVersion = strings.TrimSpace(v.Value)
			}
		case "requirements":
			if v.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(v.Content); j += 2 {
					rk := v.Content[j]
					rv := v.Content[j+1]
					if rk.Kind == yaml.ScalarNode && rk.Value == "minScionVersion" && rv.Kind == yaml.ScalarNode {
						minScionVersion = strings.TrimSpace(rv.Value)
					}
				}
			}
		}
	}
	return apiVersion, minScionVersion
}

func sanitizeYAMLError(err error) string {
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) && len(typeErr.Errors) > 0 {
		return typeErr.Errors[0]
	}
	msg := err.Error()
	if len(msg) > 256 {
		return msg[:256] + "..."
	}
	return msg
}

func validateManifest(m *Manifest, l Limits) error {
	if m.Kind != KindProjectTemplateBundle {
		return newError(ErrCodeInvalidBundle, ManifestFilename,
			fmt.Sprintf("manifest kind must be %q, got %q", KindProjectTemplateBundle, m.Kind), nil)
	}
	if !isValidSlug(m.Metadata.Name) {
		return newError(ErrCodeInvalidBundle, ManifestFilename,
			fmt.Sprintf("metadata.name %q must be a valid slug (lowercase alphanumeric and hyphens, <= 63 chars)", m.Metadata.Name), nil)
	}
	if len(m.Templates) > l.MaxTemplates {
		return newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest lists %d templates, exceeding limit of %d", len(m.Templates), l.MaxTemplates), nil)
	}
	if len(m.HarnessConfigs) > l.MaxHarnessConfigs {
		return newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest lists %d harness configs, exceeding limit of %d", len(m.HarnessConfigs), l.MaxHarnessConfigs), nil)
	}
	if len(m.Skills) > l.MaxSkills {
		return newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest lists %d skills, exceeding limit of %d", len(m.Skills), l.MaxSkills), nil)
	}
	if len(m.EnvVars) > l.MaxEnvVars {
		return newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest lists %d env vars, exceeding limit of %d", len(m.EnvVars), l.MaxEnvVars), nil)
	}

	seenTemplates := make(map[string]bool, len(m.Templates))
	for _, tmpl := range m.Templates {
		if !isValidSlug(tmpl.Slug) {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("template slug %q is invalid", tmpl.Slug), nil)
		}
		if tmpl.Name != "" && !api.IsSingleNameComponent(tmpl.Name) {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("template %q name %q must be a single name component", tmpl.Slug, tmpl.Name), nil)
		}
		if seenTemplates[tmpl.Slug] {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("duplicate template slug %q", tmpl.Slug), nil)
		}
		seenTemplates[tmpl.Slug] = true
		wantPath := "templates/" + tmpl.Slug
		if tmpl.Path != wantPath {
			return newError(ErrCodeInvalidBundle, tmpl.Path,
				fmt.Sprintf("template %q path must be %q", tmpl.Slug, wantPath), nil)
		}
	}

	// Refuse non-empty resource sections not yet supported by this release so
	// callers never have bundle sections silently accepted and dropped.
	if m.Project != nil {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "manifest section \"project\" is not supported yet", nil)
	}
	if len(m.Settings) > 0 {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "manifest section \"settings\" is not supported yet", nil)
	}
	if len(m.HarnessConfigs) > 0 {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "manifest section \"harnessConfigs\" is not supported yet", nil)
	}
	if len(m.Skills) > 0 {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "manifest section \"skills\" is not supported yet", nil)
	}
	if len(m.SkillInjections) > 0 {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "manifest section \"skillInjections\" is not supported yet", nil)
	}
	if len(m.EnvVars) > 0 {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "manifest section \"envVars\" is not supported yet", nil)
	}
	if len(m.RequiredSecrets) > 0 {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "manifest section \"requiredSecrets\" is not supported yet", nil)
	}
	if m.PreStartHook != nil {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "manifest section \"preStartHook\" is not supported yet", nil)
	}

	seenFiles := make(map[string]bool, len(m.Files))
	for i, f := range m.Files {
		if err := validateRelativePath(f.Path, l.MaxPathBytes); err != nil {
			return err
		}
		if f.Path == ManifestFilename || f.Path == ReadmeFilename {
			return newError(ErrCodeInvalidBundle, f.Path, "manifest files index must not include root manifest or README", nil)
		}
		// Every indexed file must belong to a declared template under
		// templates/<slug>/ so orphan files are rejected rather than silently
		// ignored during import.
		owned := false
		for _, tmpl := range m.Templates {
			if strings.HasPrefix(f.Path, tmpl.Path+"/") {
				owned = true
				break
			}
		}
		if !owned {
			return newError(ErrCodeInvalidBundle, f.Path, "indexed file does not belong to any declared template", nil)
		}
		if seenFiles[f.Path] {
			return newError(ErrCodeInvalidBundle, f.Path, "duplicate entry in manifest files index", nil)
		}
		seenFiles[f.Path] = true
		if i > 0 && m.Files[i-1].Path >= f.Path {
			return newError(ErrCodeInvalidBundle, f.Path, "manifest files index must be sorted by path", nil)
		}
		if f.Size < 0 {
			return newError(ErrCodeInvalidBundle, f.Path, "file size must be non-negative", nil)
		}
		if !isValidSHA256Hex(f.SHA256) {
			return newError(ErrCodeInvalidBundle, f.Path, "file sha256 must be 64 lowercase hex characters", nil)
		}
		if f.Mode != "0644" && f.Mode != "0755" {
			return newError(ErrCodeInvalidBundle, f.Path, "file mode must be 0644 or 0755", nil)
		}
	}

	return nil
}

func isValidSlug(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	return api.Slugify(s) == s
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validateRelativePath(p string, maxBytes int) error {
	if p == "" {
		return newError(ErrCodeInvalidBundle, "", "empty path in bundle", nil)
	}
	if maxBytes > 0 && len(p) > maxBytes {
		return newError(ErrCodeBundleTooLarge, p,
			fmt.Sprintf("path exceeds maximum length of %d bytes", maxBytes), nil)
	}
	if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") {
		return newError(ErrCodeInvalidBundle, p, "path must be relative with forward slashes", nil)
	}
	if path.Clean(p) != p {
		return newError(ErrCodeInvalidBundle, p, "path is not clean", nil)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return newError(ErrCodeInvalidBundle, p, "path contains invalid segment", nil)
		}
		if strings.EqualFold(seg, ".git") {
			return newError(ErrCodeInvalidBundle, p, "path must not contain .git segment", nil)
		}
	}
	return nil
}

func hasDotGitSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}
