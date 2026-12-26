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
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/gitref"
	"github.com/Masterminds/semver/v3"
	"gopkg.in/yaml.v3"
)

// MaxSkillFilesPerVersion matches the per-version file limit enforced by skill
// publish endpoints in pkg/hub.
const MaxSkillFilesPerVersion = 50

var envKeyRegexp = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// IsValidEnvKey reports whether key is a valid portable bundle env var name
// matching ^[A-Za-z_][A-Za-z0-9_]*$.
func IsValidEnvKey(key string) bool {
	return envKeyRegexp.MatchString(key)
}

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

type manifestValidationOptions struct {
	allowTemplateURIs bool
}

func validateManifest(m *Manifest, l Limits) error {
	return validateManifestWithOptions(m, l, manifestValidationOptions{})
}

func validateManifestWithOptions(m *Manifest, l Limits, opts manifestValidationOptions) error {
	if m.Kind != KindProjectTemplateBundle {
		return newError(ErrCodeInvalidBundle, ManifestFilename,
			fmt.Sprintf("manifest kind must be %q, got %q", KindProjectTemplateBundle, m.Kind), nil)
	}
	if !isValidSlug(m.Metadata.Name) {
		return newError(ErrCodeInvalidBundle, ManifestFilename,
			fmt.Sprintf("metadata.name %q must be a valid slug (lowercase alphanumeric and hyphens, <= 63 chars)", m.Metadata.Name), nil)
	}
	if m.Application != nil {
		if m.APIVersion != APIVersionV1Alpha2 {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("application section requires apiVersion %q, got %q", APIVersionV1Alpha2, m.APIVersion), nil)
		}
		if m.Application.MountName != "" && !isValidSlug(m.Application.MountName) {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("application.mountName %q must be a valid slug", m.Application.MountName), nil)
		}
		for _, plat := range m.Application.Platforms {
			if strings.TrimSpace(plat) == "" || strings.ContainsAny(plat, "\x00\r\n") {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("application.platforms entry %q is invalid", plat), nil)
			}
		}
		if src := m.Application.Source; src != nil {
			if err := validateApplicationSource(src); err != nil {
				return err
			}
		}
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
		hasPath := tmpl.Path != ""
		hasURI := tmpl.URI != ""
		if hasPath && hasURI {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("template %q path and uri are mutually exclusive", tmpl.Slug), nil)
		}
		if !hasPath && !hasURI {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("template %q must set exactly one of path or uri", tmpl.Slug), nil)
		}
		if hasPath {
			wantPath := "templates/" + tmpl.Slug
			if tmpl.Path != wantPath {
				return newError(ErrCodeInvalidBundle, tmpl.Path,
					fmt.Sprintf("template %q path must be %q", tmpl.Slug, wantPath), nil)
			}
		} else {
			if !opts.allowTemplateURIs {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("template %q uses uri, which is only supported in v1alpha2 source mode; bundle archives must be self-contained", tmpl.Slug), nil)
			}
			if m.APIVersion != APIVersionV1Alpha2 {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("template %q uri requires apiVersion %q, got %q", tmpl.Slug, APIVersionV1Alpha2, m.APIVersion), nil)
			}
			if _, err := ParseTemplateURI(tmpl.URI); err != nil {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("template %q has invalid uri: %v", tmpl.Slug, err), nil)
			}
		}
	}

	seenHCs := make(map[string]bool, len(m.HarnessConfigs))
	for _, hc := range m.HarnessConfigs {
		if !isValidSlug(hc.Slug) {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("harness config slug %q is invalid", hc.Slug), nil)
		}
		if hc.Name != "" && !api.IsSingleNameComponent(hc.Name) {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("harness config %q name %q must be a single name component", hc.Slug, hc.Name), nil)
		}
		if seenHCs[hc.Slug] {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("duplicate harness config slug %q", hc.Slug), nil)
		}
		seenHCs[hc.Slug] = true
		wantPath := "harness-configs/" + hc.Slug
		if hc.Path != wantPath {
			return newError(ErrCodeInvalidBundle, hc.Path,
				fmt.Sprintf("harness config %q path must be %q", hc.Slug, wantPath), nil)
		}
	}

	seenSkills := make(map[string]bool, len(m.Skills))
	for _, sk := range m.Skills {
		if err := api.ValidateSkillName(sk.Slug); err != nil {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("skill slug %q is invalid: %v", sk.Slug, err), nil)
		}
		if sk.Name != "" {
			if err := api.ValidateSkillName(sk.Name); err != nil {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("skill %q name %q is invalid: %v", sk.Slug, sk.Name, err), nil)
			}
			if sk.Name != sk.Slug {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("skill %q name %q must match slug", sk.Slug, sk.Name), nil)
			}
		}
		if seenSkills[sk.Slug] {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("duplicate skill slug %q", sk.Slug), nil)
		}
		seenSkills[sk.Slug] = true
		if len(sk.Versions) == 0 {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("skill %q must list at least one version", sk.Slug), nil)
		}
		seenVersions := make(map[string]bool, len(sk.Versions))
		for _, v := range sk.Versions {
			if v.Version == "" || !api.IsSingleNameComponent(v.Version) {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("skill %q version %q is invalid", sk.Slug, v.Version), nil)
			}
			if _, err := semver.NewVersion(v.Version); err != nil {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("skill %q version %q must be valid semver: %v", sk.Slug, v.Version, err), nil)
			}
			if seenVersions[v.Version] {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("skill %q has duplicate version %q", sk.Slug, v.Version), nil)
			}
			seenVersions[v.Version] = true
			wantPath := "skills/" + sk.Slug + "/" + v.Version
			if v.Path != wantPath {
				return newError(ErrCodeInvalidBundle, v.Path,
					fmt.Sprintf("skill %q version %q path must be %q", sk.Slug, v.Version, wantPath), nil)
			}
		}
	}

	seenInjectionURIs := make(map[string]bool, len(m.SkillInjections))
	for i, si := range m.SkillInjections {
		if strings.TrimSpace(si.URI) == "" {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("skillInjections[%d] is missing required field uri", i), nil)
		}
		normalized, err := api.NormalizeSkillURI(si.URI)
		if err != nil {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("skillInjections[%d] has invalid uri: %v", i, err), nil)
		}
		if seenInjectionURIs[normalized] {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("duplicate skillInjection uri %q", normalized), nil)
		}
		seenInjectionURIs[normalized] = true
		m.SkillInjections[i].URI = normalized
	}

	seenEnvKeys := make(map[string]bool, len(m.EnvVars))
	for _, ev := range m.EnvVars {
		if !envKeyRegexp.MatchString(ev.Key) {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("env var key %q is invalid", ev.Key), nil)
		}
		if isReservedEnvKey(ev.Key) {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("env var key %q is reserved for scion control-plane variables", ev.Key), nil)
		}
		if seenEnvKeys[ev.Key] {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("duplicate env var key %q", ev.Key), nil)
		}
		seenEnvKeys[ev.Key] = true
		if ev.Sensitive && ev.Value != "" {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("sensitive env var %q must not include a value in a portable bundle", ev.Key), nil)
		}
		switch ev.InjectionMode {
		case "", "always", "as_needed":
		default:
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("env var %q has invalid injectionMode %q", ev.Key, ev.InjectionMode), nil)
		}
	}

	seenSecrets := make(map[string]bool, len(m.RequiredSecrets))
	for _, rs := range m.RequiredSecrets {
		if strings.TrimSpace(rs.Key) == "" {
			return newError(ErrCodeInvalidBundle, ManifestFilename, "requiredSecrets entry is missing key", nil)
		}
		if seenSecrets[rs.Key] {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("duplicate requiredSecret key %q", rs.Key), nil)
		}
		seenSecrets[rs.Key] = true
		switch rs.Type {
		case "", "environment":
			effectiveTarget := rs.Target
			if effectiveTarget == "" {
				effectiveTarget = rs.Key
			}
			if isReservedEnvKey(effectiveTarget) {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("requiredSecret %q targets reserved env key %q", rs.Key, effectiveTarget), nil)
			}
		case "file":
			if err := ValidateFileSecretTarget(rs.Target); err != nil {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("requiredSecret %q: %v", rs.Key, err), nil)
			}
		case "on_demand":
			if rs.Target != "" && rs.Target != rs.Key {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("on_demand requiredSecret %q target must be empty or equal to key", rs.Key), nil)
			}
		default:
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("requiredSecret %q has invalid type %q", rs.Key, rs.Type), nil)
		}
	}

	if m.PreStartHook != nil {
		if !isValidSlug(m.PreStartHook.Slug) {
			return newError(ErrCodeInvalidBundle, ManifestFilename,
				fmt.Sprintf("preStartHook slug %q is invalid", m.PreStartHook.Slug), nil)
		}
		wantPath := "hooks/pre-start/" + m.PreStartHook.Slug + ".sh"
		if m.PreStartHook.Path != wantPath {
			return newError(ErrCodeInvalidBundle, m.PreStartHook.Path,
				fmt.Sprintf("preStartHook %q path must be %q", m.PreStartHook.Slug, wantPath), nil)
		}
	}

	if m.Project != nil {
		if m.Project.Workspace != nil {
			switch m.Project.Workspace.Mode {
			case "", "git", "worktree-per-agent", "shared", "empty-per-agent", "unspecified":
			default:
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("project.workspace.mode %q is invalid", m.Project.Workspace.Mode), nil)
			}
			if branch := strings.TrimSpace(m.Project.Workspace.DefaultBranch); branch != "" {
				if err := gitref.ValidBranch(branch); err != nil {
					return newError(ErrCodeInvalidBundle, ManifestFilename,
						"project.workspace.defaultBranch is invalid: "+err.Error(), nil)
				}
			}
		}
		if len(m.Project.SharedDirs) > 0 {
			if err := api.ValidateSharedDirs(m.Project.SharedDirs); err != nil {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("project.sharedDirs: %v", err), nil)
			}
		}
		for k := range m.Project.Labels {
			if strings.HasPrefix(k, "scion.io/") {
				return newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("project.labels must not contain system label %q", k), nil)
			}
		}
	}

	seenFiles := make(map[string]bool, len(m.Files))
	for i, f := range m.Files {
		if err := validateRelativePath(f.Path, l.MaxPathBytes); err != nil {
			return err
		}
		if f.Path == ManifestFilename || f.Path == ReadmeFilename {
			return newError(ErrCodeInvalidBundle, f.Path, "manifest files index must not include root manifest or README", nil)
		}
		// Every indexed file must belong to a declared resource so orphan files
		// are rejected rather than silently ignored during import.
		if !isFileOwnedByManifest(m, f.Path) {
			return newError(ErrCodeInvalidBundle, f.Path, "indexed file does not belong to any declared resource", nil)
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

// isReservedEnvKey reports whether key falls under a reserved control-plane
// environment variable prefix (SCION_*, matched case-insensitively).
func isReservedEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	for _, prefix := range api.ReservedEnvPrefixes() {
		if strings.HasPrefix(upper, strings.ToUpper(prefix)) {
			return true
		}
	}
	return false
}

// ValidateFileSecretTarget validates the target path of a file-type secret
// declaration using the same constraints enforced by the Hub secret endpoints
// (design-1174.md §4.7 S10): non-empty, no "..", and must be an absolute path
// or start with "~/".
func ValidateFileSecretTarget(target string) error {
	if target == "" {
		return fmt.Errorf("file secret target must not be empty")
	}
	if strings.Contains(target, "..") {
		return fmt.Errorf("target path must not contain '..'")
	}
	if !strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "~/") {
		return fmt.Errorf("file secret target must be an absolute path (or start with ~/)")
	}
	return nil
}

func isFileOwnedByManifest(m *Manifest, relPath string) bool {
	for _, tmpl := range m.Templates {
		if strings.HasPrefix(relPath, tmpl.EffectivePath()+"/") {
			return true
		}
	}
	for _, hc := range m.HarnessConfigs {
		if strings.HasPrefix(relPath, hc.Path+"/") {
			return true
		}
	}
	for _, sk := range m.Skills {
		for _, v := range sk.Versions {
			if strings.HasPrefix(relPath, v.Path+"/") {
				return true
			}
		}
	}
	if m.PreStartHook != nil && relPath == m.PreStartHook.Path {
		return true
	}
	if m.Application != nil && IsDataPlanePath(relPath) {
		return true
	}
	return false
}

// IsDataPlanePath reports whether relPath lies under one of the application
// data-plane directories (bin/, scripts/, files/).
func IsDataPlanePath(relPath string) bool {
	return strings.HasPrefix(relPath, "bin/") ||
		strings.HasPrefix(relPath, "scripts/") ||
		strings.HasPrefix(relPath, "files/")
}

// validateResourceFilesPresent checks that every declared file-bearing resource
// (templates, harness configs, skill versions, and pre-start hook) has its
// required files present in m.Files.
func validateResourceFilesPresent(m *Manifest) error {
	return validateResourceFilesPresentWithOptions(m, true)
}

func validateResourceFilesPresentWithOptions(m *Manifest, requireURITemplateFiles bool) error {
	for _, tmpl := range m.Templates {
		if tmpl.Path == "" && !requireURITemplateFiles {
			continue
		}
		effectivePath := tmpl.EffectivePath()
		prefix := effectivePath + "/"
		hasFile := false
		for _, fe := range m.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				hasFile = true
				break
			}
		}
		if !hasFile {
			return newError(ErrCodeInvalidBundle, effectivePath,
				fmt.Sprintf("template %q has no files under %s", tmpl.Slug, prefix), nil)
		}
	}

	for _, hc := range m.HarnessConfigs {
		prefix := hc.Path + "/"
		hasFile := false
		for _, fe := range m.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				hasFile = true
				break
			}
		}
		if !hasFile {
			return newError(ErrCodeInvalidBundle, hc.Path,
				fmt.Sprintf("harness config %q has no files under %s", hc.Slug, prefix), nil)
		}
	}

	for _, sk := range m.Skills {
		for _, v := range sk.Versions {
			prefix := v.Path + "/"
			fileCount := 0
			hasSkillMD := false
			for _, fe := range m.Files {
				if strings.HasPrefix(fe.Path, prefix) {
					fileCount++
					if fe.Path == prefix+"SKILL.md" {
						hasSkillMD = true
					}
				}
			}
			if fileCount == 0 {
				return newError(ErrCodeInvalidBundle, v.Path,
					fmt.Sprintf("skill %q version %q has no files under %s", sk.Slug, v.Version, prefix), nil)
			}
			if fileCount > MaxSkillFilesPerVersion {
				return newError(ErrCodeBundleTooLarge, v.Path,
					fmt.Sprintf("skill %q version %q has %d files, exceeding limit of %d", sk.Slug, v.Version, fileCount, MaxSkillFilesPerVersion), nil)
			}
			if !hasSkillMD {
				return newError(ErrCodeInvalidBundle, v.Path,
					fmt.Sprintf("skill %q version %q is missing required SKILL.md", sk.Slug, v.Version), nil)
			}
		}
	}

	if m.PreStartHook != nil {
		var hookEntry *FileEntry
		for i := range m.Files {
			if m.Files[i].Path == m.PreStartHook.Path {
				hookEntry = &m.Files[i]
				break
			}
		}
		if hookEntry == nil {
			return newError(ErrCodeInvalidBundle, m.PreStartHook.Path,
				fmt.Sprintf("preStartHook %q file %q is missing from bundle", m.PreStartHook.Slug, m.PreStartHook.Path), nil)
		}
		if hookEntry.Size == 0 {
			return newError(ErrCodeInvalidBundle, m.PreStartHook.Path,
				fmt.Sprintf("preStartHook %q script must not be empty", m.PreStartHook.Slug), nil)
		}
	}

	return nil
}

func validateApplicationSource(src *ApplicationSource) error {
	if src == nil {
		return nil
	}
	rawURL := strings.TrimSpace(src.URL)
	if rawURL == "" {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "application.source.url is required", nil)
	}
	if strings.ContainsAny(rawURL, "\x00\r\n") {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "application.source.url contains invalid control characters", nil)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "application.source.url must be a valid remote URL", err)
	}
	if u.User != nil {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "application.source.url must not contain embedded credentials", nil)
	}
	if strings.ContainsAny(src.Ref, "\x00\r\n") {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "application.source.ref contains invalid control characters", nil)
	}
	commit := strings.TrimSpace(src.Commit)
	if commit == "" || strings.ContainsAny(commit, "\x00\r\n \t") {
		return newError(ErrCodeInvalidBundle, ManifestFilename, "application.source.commit is required", nil)
	}
	const shaPrefix = "sha256:"
	digest := strings.TrimSpace(src.Digest)
	if !strings.HasPrefix(digest, shaPrefix) || !isValidSHA256Hex(strings.TrimPrefix(digest, shaPrefix)) {
		return newError(ErrCodeInvalidBundle, ManifestFilename,
			fmt.Sprintf("application.source.digest %q must be a sha256:<64 lowercase hex> digest", src.Digest), nil)
	}
	return nil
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
