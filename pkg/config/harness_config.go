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
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"gopkg.in/yaml.v3"
)

const harnessConfigsDirName = "harness-configs"

// ShellHarnessConfigName is the reserved name of the built-in shell harness
// config used for user-specified execution containers (ptone/scion#8812).
// Unlike "generic", it cannot be shadowed by on-disk or Hub-stored configs.
const ShellHarnessConfigName = state.ShellHarnessName

// ErrHarnessConfigNotFound marks a FindHarnessConfigDir failure where the
// named harness-config was not found in any searched location (template,
// project, or global directories). Wrapped into the returned error so
// callers (e.g. the runtime broker's create/provision handlers) can
// classify an unresolvable name as a client-facing 4xx naming the resource,
// instead of folding it into a generic 5xx (ptone/scion#1316 fault 3).
var ErrHarnessConfigNotFound = errors.New("harness-config not found")

// HarnessConfigNotFoundError is the typed form of ErrHarnessConfigNotFound
// (errors.Is(err, ErrHarnessConfigNotFound) still matches). Error() keeps
// the full diagnostic text, including every directory searched; Name is the
// requested harness-config name, safe for client-facing messages
// (ptone/scion#3113).
type HarnessConfigNotFoundError struct {
	Name     string
	Searched []string
}

func (e *HarnessConfigNotFoundError) Error() string {
	return fmt.Sprintf("harness-config %q not found (searched: %s): %s", e.Name, strings.Join(e.Searched, ", "), ErrHarnessConfigNotFound.Error())
}

func (e *HarnessConfigNotFoundError) Unwrap() error { return ErrHarnessConfigNotFound }

// HarnessConfigDir represents a harness-config directory on disk.
// Located at ~/.scion/harness-configs/<name>/ or .scion/harness-configs/<name>/
type HarnessConfigDir struct {
	Name   string             // Directory name (e.g., "claude", "gemini-experimental")
	Path   string             // Absolute path to the directory
	Config HarnessConfigEntry // Parsed config.yaml content
	// Source records which resolution branch produced this directory (see
	// HarnessConfigSource). Empty when loaded directly via
	// LoadHarnessConfigDir outside the resolvers.
	Source HarnessConfigSource

	// root and rel record the trusted directory loadHarnessConfigTier found
	// this directory from and its slash-separated path below it, for
	// OpenDir; both are empty for a directory loaded another way.
	root, rel string

	// projectTier is set when FindHarnessConfigDir resolved this directory
	// from the project's own harness-configs directory (FromProjectTier).
	projectTier bool
}

// FromProjectTier reports whether FindHarnessConfigDir resolved d from the
// project's own harness-configs directory, as opposed to a template's, the
// global directory or a hub-hydrated copy. Source does not tell the project
// and global tiers apart (both are HarnessConfigSourceBrokerLocal). A
// project directory that is the global directory itself counts as global.
func (d *HarnessConfigDir) FromProjectTier() bool {
	return d != nil && d.projectTier
}

// HarnessConfigSource names the resolution branch a harness-config came from.
// It is provenance only: it is reported on agent info so operators can tell
// which branch supplied the bundle an agent ran (ptone/scion#620). It names
// the branch, not who manages the content: only HarnessConfigSourceHubHydrated
// guarantees the hub's harness-config record was used, but the other values do
// not by themselves mean the content is unmanaged (see each constant).
type HarnessConfigSource string

const (
	// HarnessConfigSourceHubHydrated is the hub harness-config record named
	// by the dispatch, hydrated (or read from co-located storage) for it.
	HarnessConfigSourceHubHydrated HarnessConfigSource = "hub-hydrated"
	// HarnessConfigSourceTemplateBundled is a harness-configs/<name> directory
	// inside one of the agent's template directories. That template may
	// itself be hub-managed (hydrated for the dispatch) or local; this value
	// does not distinguish the two.
	HarnessConfigSourceTemplateBundled HarnessConfigSource = "template-bundled"
	// HarnessConfigSourceBrokerLocal is a project-level or global
	// harness-configs/<name> directory on the broker's filesystem. For a
	// hub-native project the project directory is broker storage under
	// ~/.scion/projects/<name>; either way, it is not the hub harness-config
	// record the dispatch may have named.
	HarnessConfigSourceBrokerLocal HarnessConfigSource = "broker-local"
	// HarnessConfigSourceBuiltin is the synthetic "generic" entry, which has
	// no directory at all.
	HarnessConfigSourceBuiltin HarnessConfigSource = "builtin"
	// HarnessConfigSourceUnresolved is reported when no harness-config
	// directory was resolved at start (no name resolved, or the named one
	// did not resolve, and the harness was built from settings or the bare
	// harness type instead), so a stale earlier value is not left on the
	// record.
	HarnessConfigSourceUnresolved HarnessConfigSource = "unresolved"
)

// BuiltinShellHarnessConfigDir returns the synthetic built-in harness-config
// entry for the reserved "shell" execution container harness (ptone/scion#8812).
func BuiltinShellHarnessConfigDir() *HarnessConfigDir {
	return &HarnessConfigDir{
		Name:   ShellHarnessConfigName,
		Config: HarnessConfigEntry{Harness: ShellHarnessConfigName, Image: "scion-base:latest", User: "scion"},
		Source: HarnessConfigSourceBuiltin,
	}
}

// ResolveHarnessConfigDir is the single resolution order for an agent's
// harness-config directory, shared by provisioning (pkg/agent), harness
// construction (pkg/harness.Resolve) and the runtime broker's preflights
// (auth/env-gather and the harness-config policy gate), so they all evaluate
// the same bundle:
//
//  1. hydratedPath, when non-empty: the hub-hydrated copy for this dispatch.
//     It is used unconditionally and never merged with an on-disk copy of
//     the same name; a load failure is returned rather than falling back,
//     because launch would not fall back either.
//  2. Otherwise FindHarnessConfigDir: template-bundled, then project, then
//     global directories (then the synthetic "generic" entry).
//
// The returned directory's Source records which branch resolved it.
//
// A non-empty name must be exactly one path component (checkLookupName); any
// other name is refused with ErrInvalidResourceName. The empty name loads the
// hydrated copy on that branch (it is loaded whatever name resolves) and
// finds nothing on the other.
func ResolveHarnessConfigDir(hydratedPath, name, projectPath string, templatePaths ...string) (*HarnessConfigDir, error) {
	if err := checkLookupName(name); err != nil {
		return nil, err
	}
	if name == ShellHarnessConfigName {
		return BuiltinShellHarnessConfigDir(), nil
	}
	if hydratedPath != "" {
		hcDir, err := LoadHarnessConfigDir(hydratedPath)
		if err != nil {
			return nil, err
		}
		hcDir.Source = HarnessConfigSourceHubHydrated
		return hcDir, nil
	}
	return FindHarnessConfigDir(name, projectPath, templatePaths...)
}

// isGlobalDirPath reports whether dir is the global Scion directory, whose
// harness-configs directory is the global tier even when it is reached as a
// project directory.
func isGlobalDirPath(dir string) bool {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return false
	}
	a, errA := filepath.Abs(dir)
	b, errB := filepath.Abs(globalDir)
	return errA == nil && errB == nil && filepath.Clean(a) == filepath.Clean(b)
}

// LoadHarnessConfigDir loads a harness-config from an on-disk directory.
func LoadHarnessConfigDir(dirPath string) (*HarnessConfigDir, error) {
	absPath, err := filepath.Abs(dirPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}

	d, err := scionfs.Open(absPath, scionfs.Options{
		Policy:       scionfs.PolicyProjectReadOnly,
		MaxReadBytes: maxHarnessConfigFileBytes,
	})
	if err != nil {
		if errors.Is(err, scionfs.ErrNotDirectory) {
			return nil, fmt.Errorf("harness-config path is not a directory: %s: %w", absPath, err)
		}
		return nil, fmt.Errorf("harness-config directory not found: %w", err)
	}
	defer func() { _ = d.Close() }()

	data, err := d.ReadFile("config.yaml")
	if err != nil {
		return nil, fmt.Errorf("failed to read config.yaml: %w", err)
	}

	entry, err := parseValidatedHarnessConfig(data)
	if err != nil {
		return nil, err
	}
	// Agent Plugins support comes from the bundle sidecar when present; a
	// capabilities.agent_plugins value in config.yaml is the fallback.
	// An invalid sidecar degrades to "no" with a warning; it never fails the
	// load.
	ApplyAgentPluginsSidecarDir(&entry, absPath)
	// The no-auth env comes only from its bundle sidecar.
	applyNoAuthEnvSidecar(&entry, d.ReadFile, filepath.Join(absPath, NoAuthEnvSidecarFile))
	// Usage metering capabilities come only from usage.yaml.
	ApplyUsageSidecarDir(&entry, absPath)
	// Per-alias thinking levels come only from model-alias-thinking-levels.yaml.
	ApplyModelAliasThinkingLevelsSidecarDir(&entry, absPath)

	name, err := harnessConfigDirName(entry, filepath.Base(absPath))
	if err != nil {
		return nil, err
	}

	return &HarnessConfigDir{
		Name:   name,
		Path:   absPath,
		Config: entry,
	}, nil
}

// LoadHarnessConfigFromFiles is LoadHarnessConfigDir for a harness-config
// directory whose files the caller reads: read returns the content of a file
// of the directory by its name (config.yaml, AgentPluginsSidecarFile,
// NoAuthEnvSidecarFile), and an error wrapping fs.ErrNotExist when the file
// is absent. dirName is the
// directory's base name (the Name fallback) and where locates the directory
// in messages; it is also the returned Path. The validation, the sidecar
// handling and the name rules are LoadHarnessConfigDir's. It reads nothing
// itself, so a caller can serve read from verified content (for example
// files read through an os.Root).
func LoadHarnessConfigFromFiles(dirName, where string, read func(name string) ([]byte, error)) (*HarnessConfigDir, error) {
	data, err := read("config.yaml")
	if err != nil {
		return nil, fmt.Errorf("failed to read config.yaml: %w", err)
	}

	entry, err := parseValidatedHarnessConfig(data)
	if err != nil {
		return nil, err
	}
	sidecarPath := filepath.Join(where, AgentPluginsSidecarFile)
	sidecar, err := read(AgentPluginsSidecarFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		c := invalidAgentPluginsSidecar(fmt.Errorf("invalid %s: %w", AgentPluginsSidecarFile, err), sidecarPath)
		entry.AgentPluginsSidecar = &c
	default:
		applyAgentPluginsSidecar(&entry, sidecar, sidecarPath)
	}
	applyNoAuthEnvSidecar(&entry, read, filepath.Join(where, NoAuthEnvSidecarFile))
	applyUsageSidecarFromReader(&entry, read, filepath.Join(where, UsageSidecarFile))
	applyModelAliasThinkingLevelsSidecarFromReader(&entry, read, filepath.Join(where, ModelAliasThinkingLevelsSidecarFile))

	name, err := harnessConfigDirName(entry, dirName)
	if err != nil {
		return nil, err
	}

	return &HarnessConfigDir{
		Name:   name,
		Path:   where,
		Config: entry,
	}, nil
}

// parseValidatedHarnessConfig validates config.yaml bytes against the
// schema, parses them and checks the blocks the schema cannot express
// (LoadHarnessConfigDir's and LoadHarnessConfigFromFiles' shared rules).
func parseValidatedHarnessConfig(data []byte) (HarnessConfigEntry, error) {
	if validationErrors, err := ValidateHarnessConfig(data); err != nil {
		return HarnessConfigEntry{}, err
	} else if len(validationErrors) > 0 {
		return HarnessConfigEntry{}, fmt.Errorf("invalid config.yaml: %s", validationErrors[0].Error())
	}

	var entry HarnessConfigEntry
	if err := unmarshalHarnessConfigYAML(data, &entry); err != nil {
		return HarnessConfigEntry{}, fmt.Errorf("failed to parse config.yaml: %w", err)
	}
	ApplyHarnessAuthTypeDefaults(&entry)

	if err := ValidateHarnessHomePaths(entry); err != nil {
		return HarnessConfigEntry{}, fmt.Errorf("invalid config.yaml: %w", err)
	}

	// The schema cannot express ordering or duration ranges; enforce them
	// here so a bad block fails at load like any other schema error.
	if err := entry.Thinking.Validate(); err != nil {
		return HarnessConfigEntry{}, fmt.Errorf("invalid config.yaml: %w", err)
	}
	if err := entry.Ready.Validate(); err != nil {
		return HarnessConfigEntry{}, fmt.Errorf("invalid config.yaml: %w", err)
	}
	if err := entry.Delivery.Validate(); err != nil {
		return HarnessConfigEntry{}, fmt.Errorf("invalid config.yaml: %w", err)
	}
	return entry, nil
}

// ValidateHarnessHomePaths checks the harness-config fields that name a
// path in the agent home: system_prompt_file, instructions_file, skills_dir
// and config_dir. Each must be empty or pass IsHomeRelPath, so it cannot
// name a path outside the home. The error names the field, not its value.
func ValidateHarnessHomePaths(entry HarnessConfigEntry) error {
	for _, f := range []struct{ key, val string }{
		{"system_prompt_file", entry.SystemPromptFile},
		{"instructions_file", entry.InstructionsFile},
		{"skills_dir", entry.SkillsDir},
		{"config_dir", entry.ConfigDir},
	} {
		if f.val != "" && !IsHomeRelPath(f.val) {
			return fmt.Errorf("%s must be a relative path inside the agent home", f.key)
		}
	}
	return nil
}

// IsHomeRelPath reports whether value names an entry below a directory:
// a local relative path (filepath.IsLocal: not absolute, not empty, not
// leaving the directory), not the directory itself after cleaning, and
// with no ".." element even before cleaning ("a/../b" is refused), the
// same rule pkg/agenthome applies to paths below an agent home.
func IsHomeRelPath(value string) bool {
	if !filepath.IsLocal(value) || filepath.Clean(value) == "." {
		return false
	}
	for _, p := range strings.Split(filepath.ToSlash(value), "/") {
		if p == ".." {
			return false
		}
	}
	return true
}

// harnessConfigDirName is the harness-config's name: config.yaml's name when
// set (it must not contain path components or separators), otherwise
// dirName.
func harnessConfigDirName(entry HarnessConfigEntry, dirName string) (string, error) {
	if entry.Name == "" {
		return dirName, nil
	}
	if entry.Name == "." || entry.Name == ".." || strings.ContainsAny(entry.Name, "/\\") {
		return "", fmt.Errorf("invalid name in config.yaml: %q contains path components or separators", entry.Name)
	}
	return entry.Name, nil
}

// applyHarnessConfigMapAuthTypeDefaults applies ApplyHarnessAuthTypeDefaults
// to every entry in a decoded harness_configs map.
//
// Defaults are applied explicitly at decode/load boundaries rather than via
// UnmarshalYAML/UnmarshalJSON methods on HarnessConfigEntry, because callers
// such as pkg/hub/projecttransfer embed HarnessConfigEntry with yaml:",inline"
// alongside sibling fields (e.g., Hub); promoting custom unmarshalers onto the
// outer struct would cause yaml.v3 to skip those sibling fields.
func applyHarnessConfigMapAuthTypeDefaults(configs map[string]HarnessConfigEntry) {
	for name, entry := range configs {
		ApplyHarnessAuthTypeDefaults(&entry)
		configs[name] = entry
	}
}

// ApplyHarnessAuthTypeDefaults fills in capability and autodetect entries
// implied by auth types declared in auth.types that cannot live in bundled
// config.yaml without failing pre-#3698 schema validation
// (TestHarnessConfigs_ValidateAgainstPre3698Schema, ptone/scion#5196).
//
// When auth.types declares "bedrock":
//   - capabilities.auth.bedrock defaults to support: "yes" when capabilities is
//     present and capabilities.auth.bedrock.support is unset (an explicit "no"
//     or "partial" in config.yaml is preserved);
//   - auth.autodetect.env gets AWS_BEARER_TOKEN_BEDROCK -> "bedrock" via
//     api.ApplyHarnessAuthMetadataDefaults.
func ApplyHarnessAuthTypeDefaults(e *HarnessConfigEntry) {
	if e == nil || e.Auth == nil {
		return
	}
	if _, hasBedrock := e.Auth.Types["bedrock"]; !hasBedrock {
		return
	}
	if e.Capabilities != nil && e.Capabilities.Auth.Bedrock.Support == "" {
		e.Capabilities.Auth.Bedrock = api.CapabilityField{Support: api.SupportYes}
	}
	api.ApplyHarnessAuthMetadataDefaults(e.Auth)
}

// ParseHarnessConfigYAML unmarshals raw config.yaml bytes into a
// HarnessConfigEntry without validation or path resolution.
func ParseHarnessConfigYAML(data []byte) (HarnessConfigEntry, error) {
	var entry HarnessConfigEntry
	if err := unmarshalHarnessConfigYAML(data, &entry); err != nil {
		return HarnessConfigEntry{}, err
	}
	ApplyHarnessAuthTypeDefaults(&entry)
	return entry, nil
}

func unmarshalHarnessConfigYAML(data []byte, entry *HarnessConfigEntry) error {
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return err
	}
	if node.Kind == 0 {
		return nil
	}
	if err := node.Decode(entry); err != nil {
		return err
	}
	applyImageVolumeReadOnlyDefaultsFromNode(entry.Volumes, &node)
	return nil
}

// applyImageVolumeReadOnlyDefaultsFromNode sets ReadOnly=true on decoded
// type "image" volume mounts whose raw YAML mapping in the top-level "volumes"
// sequence omitted the read_only key (leaving explicit false or null as false
// for validation).
func applyImageVolumeReadOnlyDefaultsFromNode(vols []api.VolumeMount, root *yaml.Node) {
	if len(vols) == 0 || root == nil {
		return
	}
	doc := root
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		doc = doc.Content[0]
	}
	if doc.Kind == yaml.AliasNode && doc.Alias != nil {
		doc = doc.Alias
	}
	if doc.Kind != yaml.MappingNode {
		return
	}
	var volumesSeq *yaml.Node
	for i := 0; i+1 < len(doc.Content); i += 2 {
		key := doc.Content[i]
		if key.Kind == yaml.ScalarNode && strings.EqualFold(key.Value, "volumes") {
			volumesSeq = doc.Content[i+1]
			break
		}
	}
	if volumesSeq == nil {
		return
	}
	if volumesSeq.Kind == yaml.AliasNode && volumesSeq.Alias != nil {
		volumesSeq = volumesSeq.Alias
	}
	if volumesSeq.Kind != yaml.SequenceNode {
		return
	}
	for i := 0; i < len(vols) && i < len(volumesSeq.Content); i++ {
		if !vols[i].IsOCIImage() {
			continue
		}
		item := volumesSeq.Content[i]
		if item.Kind == yaml.AliasNode && item.Alias != nil {
			item = item.Alias
		}
		if item.Kind != yaml.MappingNode {
			continue
		}
		hasReadOnly := false
		for j := 0; j+1 < len(item.Content); j += 2 {
			k := item.Content[j]
			if k.Kind == yaml.ScalarNode && strings.EqualFold(k.Value, "read_only") {
				hasReadOnly = true
				break
			}
		}
		if !hasReadOnly {
			vols[i].ReadOnly = true
		}
	}
}

// FindHarnessConfigDir resolves a harness-config by name, checking template-level,
// project-level, then global directories.
// Optional templatePaths specify template directories whose harness-configs/
// subdirectories are checked first (highest precedence), per the harness-agnostic
// template design (§3.4).
//
// A non-empty name must be exactly one path component (checkLookupName); any
// other name is refused with ErrInvalidResourceName before anything is looked
// up. The empty name finds nothing (no tier holds it).
// Each tier's directory is opened from a trusted root (the project's .scion
// directory, the global directory, or for a template elsewhere the
// template's parent; templateTierRoot) and walked, with its files read,
// without following a symbolic link (loadHarnessConfigTier).
func FindHarnessConfigDir(name string, projectPath string, templatePaths ...string) (*HarnessConfigDir, error) {
	if err := checkLookupName(name); err != nil {
		return nil, err
	}
	// The "shell" harness config is reserved and cannot be shadowed by any
	// template, project, or global directory (ptone/scion#8812).
	if name == ShellHarnessConfigName {
		return BuiltinShellHarnessConfigDir(), nil
	}

	// Track which directories were searched so the error message is actionable.
	var searched []string

	// Check template-level first (highest precedence).
	// If the directory exists but is invalid (e.g. missing config.yaml),
	// fall through to project/global rather than returning an error.
	for _, tplPath := range templatePaths {
		searched = append(searched, filepath.Join(tplPath, harnessConfigsDirName, name))
		root, rel := templateTierRoot(tplPath, projectPath)
		if hcDir := loadHarnessConfigTier(root, rel, name, "template"); hcDir != nil {
			hcDir.Source = HarnessConfigSourceTemplateBundled
			return hcDir, nil
		}
	}

	// Check project-level. A hub-managed workspace root without a .scion
	// entry has no project tier: its own harness-configs/ is workspace
	// content.
	if projectPath != "" && !isHubWorkspaceRootWithoutScion(projectPath) {
		searched = append(searched, filepath.Join(projectPath, harnessConfigsDirName, name))
		if hcDir := loadHarnessConfigTier(projectPath, "", name, "project"); hcDir != nil {
			hcDir.Source = HarnessConfigSourceBrokerLocal
			hcDir.projectTier = !isGlobalDirPath(projectPath)
			return hcDir, nil
		}
	}

	// Check global directory
	globalDir, err := GetGlobalDir()
	if err == nil {
		searched = append(searched, filepath.Join(globalDir, harnessConfigsDirName, name))
		if hcDir := loadHarnessConfigTier(globalDir, "", name, "global"); hcDir != nil {
			hcDir.Source = HarnessConfigSourceBrokerLocal
			return hcDir, nil
		}
	}

	// The "generic" harness has no embedded files and therefore no on-disk
	// directory.  Return a synthetic entry so callers (e.g. template-sync
	// agents) can proceed without a physical harness-config dir.
	//
	// Its image is the shared base, scion-base:latest (moved under the
	// configured image_registry like any short-form image), not a
	// harness-specific image. A deployment that moves only the harness
	// :latest tags after a rebuild leaves generic agents on the old base, so
	// scion-base:latest must be moved together with them; image-build/README.md
	// ("Tagging") says so. A generic harness-config dir with its own image
	// takes precedence over this entry.
	if name == "generic" {
		return &HarnessConfigDir{
			Name:   "generic",
			Config: HarnessConfigEntry{Harness: "generic", Image: "scion-base:latest", User: "scion"},
			Source: HarnessConfigSourceBuiltin,
		}, nil
	}

	return nil, &HarnessConfigNotFoundError{Name: name, Searched: searched}
}

// ListHarnessConfigDirs lists all available harness-configs.
// Project-level configs take precedence over global configs with the same name.
func ListHarnessConfigDirs(projectPath string) ([]*HarnessConfigDir, error) {
	seen := make(map[string]*HarnessConfigDir)

	// Load global configs first (lower precedence)
	globalDir, err := GetGlobalDir()
	if err == nil {
		loadHarnessConfigsFromDir(filepath.Join(globalDir, harnessConfigsDirName), seen)
	}

	// Load project-level configs (higher precedence, overwrites global)
	if projectPath != "" {
		loadHarnessConfigsFromDir(filepath.Join(projectPath, harnessConfigsDirName), seen)
	}

	// Sort by name for deterministic output
	result := make([]*HarnessConfigDir, 0, len(seen))
	for _, hc := range seen {
		result = append(result, hc)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})

	return result, nil
}

// loadHarnessConfigsFromDir loads all harness-config directories from a parent dir.
func loadHarnessConfigsFromDir(parentDir string, into map[string]*HarnessConfigDir) {
	d, err := scionfs.Open(parentDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return
	}
	defer func() { _ = d.Close() }()

	entries, err := d.ReadDir(".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || scionfs.IsSymlinkOrReparse(entry.Type()) {
			continue
		}
		if entry.Name() == ShellHarnessConfigName {
			slog.Warn("skipping reserved on-disk harness-config directory",
				"name", entry.Name(), "path", filepath.Join(parentDir, entry.Name()))
			continue
		}
		hc, err := LoadHarnessConfigDir(filepath.Join(parentDir, entry.Name()))
		if err != nil {
			continue
		}
		if hc.Name == ShellHarnessConfigName {
			slog.Warn("skipping reserved on-disk harness-config",
				"name", hc.Name, "path", hc.Path)
			continue
		}
		into[hc.Name] = hc
	}
}

// SeedHarnessConfig populates a harness-config directory from embedded defaults.
// targetDir is e.g. ~/.scion/harness-configs/claude/
func SeedHarnessConfig(targetDir string, h api.Harness, force bool) error {
	embedsFS, basePath := h.GetHarnessEmbedsFS()
	if basePath == "" {
		// Generic harness has no embeds
		return nil
	}

	homeDir := filepath.Join(targetDir, "home")

	// Create target directories safely via scionfs
	hcDir, err := openCreateScionDir(targetDir, 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly, ExplicitMode: true})
	if err != nil {
		return fmt.Errorf("failed to create harness-config directory: %w", err)
	}
	defer func() { _ = hcDir.Close() }()

	if err := hcDir.MkdirAll("home", 0o755); err != nil {
		return fmt.Errorf("failed to create harness-config home directory: %w", err)
	}

	// Create config dir inside home if the harness specifies one
	configDir := h.DefaultConfigDir()
	if configDir != "" {
		if err := hcDir.MkdirAll(path.Join("home", filepath.ToSlash(configDir)), 0o755); err != nil {
			return fmt.Errorf("failed to create config directory: %w", err)
		}
	}

	manifest := newHarnessConfigManifestSession(hcDir, targetDir, time.Now(), force)

	// Seed config.yaml (always write to keep in sync with embedded defaults)
	if err := seedFileFromGenericFS(embedsFS, basePath, "config.yaml", filepath.Join(targetDir, "config.yaml"), force, true); err != nil {
		return fmt.Errorf("failed to seed config.yaml: %w", err)
	}

	// Seed home directory files from the harness embeds
	// Walk all files in the embed FS and place them under home/
	// except config.yaml and scion-agent.yaml which go at the top level
	err = fs.WalkDir(embedsFS, basePath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		// Get filename relative to the base path
		relPath, err := filepath.Rel(basePath, p)
		if err != nil {
			return err
		}

		// Skip config.yaml (already handled separately)
		if relPath == "config.yaml" {
			return nil
		}

		targetPath := mapEmbedFileToHarnessConfigPath(targetDir, homeDir, configDir, relPath)
		if targetPath == "" {
			return nil
		}

		targetRel, err := filepath.Rel(targetDir, targetPath)
		if err != nil {
			return err
		}
		targetRel = filepath.ToSlash(targetRel)

		if isProvisionerOwnedFile(relPath) {
			if parentRel := path.Dir(targetRel); parentRel != "." {
				if err := hcDir.MkdirAll(parentRel, 0o755); err != nil {
					return err
				}
			}
			return seedHarnessConfigFile(embedsFS, basePath, relPath, targetPath, force)
		}

		return manifest.seedBundledFile(embedsFS, basePath, relPath, targetRel, targetPath)
	})
	if err != nil {
		return fmt.Errorf("failed to seed harness-config files: %w", err)
	}

	if err := manifest.save(); err != nil {
		return fmt.Errorf("failed to write harness-config seed manifest: %w", err)
	}

	return nil
}

func mapEmbedFileToHarnessConfigPath(targetDir, homeDir, configDir, fileName string) string {
	cleanName := filepath.ToSlash(filepath.Clean(fileName))
	if cleanName == "." || cleanName == ".." || cleanName == "" || cleanName == "config.yaml" || cleanName == "scion-agent.yaml" {
		return ""
	}
	if strings.HasPrefix(cleanName, "../") || filepath.IsAbs(cleanName) {
		return ""
	}

	if strings.HasPrefix(cleanName, "home/") {
		return filepath.Join(homeDir, filepath.FromSlash(strings.TrimPrefix(cleanName, "home/")))
	}

	if isHarnessConfigRootSupportFile(cleanName) {
		return filepath.Join(targetDir, filepath.FromSlash(cleanName))
	}

	return mapEmbedFileToHomePath(homeDir, configDir, cleanName)
}

func isHarnessConfigRootSupportFile(relPath string) bool {
	if relPath == "provision.py" || relPath == "dialect.yaml" || relPath == "capture_auth.py" || relPath == "scion_harness.py" || relPath == AgentPluginsSidecarFile || relPath == NoAuthEnvSidecarFile || relPath == UsageSidecarFile || relPath == ModelAliasThinkingLevelsSidecarFile {
		return true
	}
	for _, prefix := range []string{"schema/", "schemas/", "examples/", "tests/fixtures/"} {
		if strings.HasPrefix(relPath, prefix) {
			return true
		}
	}
	return false
}

// mapEmbedFileToHomePath maps an embed filename to its target path under homeDir.
// Files are placed according to harness conventions.
func mapEmbedFileToHomePath(homeDir, configDir, fileName string) string {
	switch fileName {
	case "bashrc":
		return filepath.Join(homeDir, ".bashrc")
	case "settings.json", "system_prompt.md":
		if configDir != "" {
			return filepath.Join(homeDir, configDir, fileName)
		}
		return ""
	case ".claude.json":
		return filepath.Join(homeDir, ".claude.json")
	case ".geminiignore":
		if configDir != "" {
			return filepath.Join(homeDir, configDir, ".geminiignore")
		}
		return filepath.Join(homeDir, ".geminiignore")
	case "config.toml":
		return filepath.Join(homeDir, ".codex", "config.toml")
	case "scion_notify.sh":
		return filepath.Join(homeDir, ".codex", "scion_notify.sh")
	case "opencode.json":
		if configDir != "" {
			return filepath.Join(homeDir, configDir, "opencode.json")
		}
		return ""
	default:
		// For unknown files, place them in the config dir if available
		if configDir != "" {
			return filepath.Join(homeDir, configDir, fileName)
		}
		return filepath.Join(homeDir, fileName)
	}
}

// ComputeHarnessConfigRevision returns a content hash uniquely identifying
// the on-disk state of a harness-config directory. The hash combines the
// SHA-256 of every file under dirPath (sorted by relative path) so two dirs
// with identical content produce the same revision string.
//
// Used by Phase 3 to stamp api.AgentInfo.HarnessConfigRevision when an
// agent is provisioned. For Hub-distributed harness-configs the value will
// match the manifest ContentHash recorded by the Hub's sync machinery; for
// local-only or built-in seeded configs it provides a stable local
// revision useful for audit.
//
// Backups and atomic-write temp files (see IsHarnessConfigTransientFile) are
// not part of the config and do not count towards the revision.
//
// Returns "" when dirPath is empty or unreadable. Errors hashing individual
// files are skipped so a transient FS error does not block agent creation;
// the result still reflects the readable subset of files.
func ComputeHarnessConfigRevision(dirPath string) string {
	if dirPath == "" {
		return ""
	}
	rootDir, err := scionfs.Open(dirPath, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return ""
	}
	defer func() { _ = rootDir.Close() }()

	files, err := rootDir.ReadDir(".")
	if err != nil || len(files) == 0 {
		return ""
	}
	type fileHash struct {
		Path string
		Hash string
	}
	var hashes []fileHash
	skipBasenames := map[string]bool{
		"cloudbuild.yaml": true,
		"README.md":       true,
		".gitkeep":        true,
	}
	walk := func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if scionfs.IsSymlinkOrReparse(d.Type()) {
			return nil
		}
		if d.IsDir() {
			// Prune transient directories like transfer.CollectFiles does,
			// so sync and revision see the same file set.
			if rel != "." && IsHarnessConfigTransientFile(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if skipBasenames[d.Name()] || IsHarnessConfigTransientFile(d.Name()) {
			return nil
		}
		f, _, openErr := rootDir.OpenRead(rel)
		if openErr != nil {
			return nil
		}
		defer func() { _ = f.Close() }()
		h := sha256.New()
		if _, copyErr := io.Copy(h, f); copyErr != nil {
			return nil
		}
		hashes = append(hashes, fileHash{
			Path: filepath.ToSlash(rel),
			Hash: hex.EncodeToString(h.Sum(nil)),
		})
		return nil
	}
	if err := rootDir.WalkDir(".", scionfs.WalkOptions{}, walk); err != nil {
		return ""
	}
	if len(hashes) == 0 {
		return ""
	}
	sort.Slice(hashes, func(i, j int) bool { return hashes[i].Path < hashes[j].Path })
	combined := sha256.New()
	for _, fh := range hashes {
		combined.Write([]byte(fh.Path))
		combined.Write([]byte{0})
		combined.Write([]byte(fh.Hash))
		combined.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(combined.Sum(nil))
}

var seedSkipFiles = map[string]bool{
	"Dockerfile":         true,
	"cloudbuild.yaml":    true,
	"README.md":          true,
	"provision_test.py":  true,
	".gitkeep":           true,
	"init-firewall.sh":   true,
	"package.json":       true,
	"package-lock.json":  true,
	"__init__.py":        true,
	"check_cli_flags.py": true,
}

var seedSkipPatterns = []string{
	"*.test.mjs",
	"*_test.py",
}

// IsHarnessConfigSeedSkipFile reports whether a bundled harness file is omitted
// when seeding or upgrading a harness-config directory. It checks the file's
// basename against exact names in seedSkipFiles and glob patterns in
// seedSkipPatterns.
func IsHarnessConfigSeedSkipFile(relPath string) bool {
	base := path.Base(filepath.ToSlash(relPath))
	if seedSkipFiles[base] {
		return true
	}
	for _, pattern := range seedSkipPatterns {
		if matched, err := path.Match(pattern, base); err == nil && matched {
			return true
		}
	}
	return false
}

// SeedHarnessConfigFromDir populates a harness-config directory from an
// fs.FS-backed harness source directory (typically a sub-tree of the embedded
// harnesses/ FS). Unlike SeedHarnessConfig, this does not require a
// compiled-in api.Harness — it reads config.yaml from the source to discover
// the harness name and config_dir.
func SeedHarnessConfigFromDir(targetDir string, sourceFS fs.FS, sourcePath string, force bool) error {
	configData, err := fs.ReadFile(sourceFS, filepath.ToSlash(filepath.Join(sourcePath, "config.yaml")))
	if err != nil {
		return fmt.Errorf("failed to read config.yaml from source: %w", err)
	}

	var entry HarnessConfigEntry
	if err := unmarshalHarnessConfigYAML(configData, &entry); err != nil {
		return fmt.Errorf("failed to parse config.yaml: %w", err)
	}
	ApplyHarnessAuthTypeDefaults(&entry)
	if err := ValidateHarnessHomePaths(entry); err != nil {
		return fmt.Errorf("invalid config.yaml: %w", err)
	}

	configDir := entry.ConfigDir
	homeDir := filepath.Join(targetDir, "home")

	hcDir, err := openCreateScionDir(targetDir, 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly, ExplicitMode: true})
	if err != nil {
		return fmt.Errorf("failed to create harness-config directory: %w", err)
	}
	defer func() { _ = hcDir.Close() }()

	if err := hcDir.MkdirAll("home", 0o755); err != nil {
		return fmt.Errorf("failed to create harness-config home directory: %w", err)
	}
	if configDir != "" {
		if err := hcDir.MkdirAll(path.Join("home", filepath.ToSlash(configDir)), 0o755); err != nil {
			return fmt.Errorf("failed to create config directory: %w", err)
		}
	}

	manifest := newHarnessConfigManifestSession(hcDir, targetDir, time.Now(), force)

	// Seed config.yaml (always overwrite to keep in sync with embedded
	// defaults). Provisioner-owned scripts are likewise refreshed in the walk
	// below. Other bundled files (dialect.yaml, home/*) use the 3-way seed
	// manifest to refresh unmodified files while preserving local edits.
	if err := seedFileFromGenericFS(sourceFS, sourcePath, "config.yaml", filepath.Join(targetDir, "config.yaml"), force, true); err != nil {
		return fmt.Errorf("failed to seed config.yaml: %w", err)
	}

	err = fs.WalkDir(sourceFS, sourcePath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		relPath, err := filepath.Rel(sourcePath, p)
		if err != nil {
			return err
		}
		relPath = filepath.ToSlash(relPath)

		if relPath == "config.yaml" {
			return nil
		}

		if IsHarnessConfigSeedSkipFile(relPath) {
			return nil
		}

		targetPath := mapEmbedFileToHarnessConfigPath(targetDir, homeDir, configDir, relPath)
		if targetPath == "" {
			return nil
		}

		targetRel, err := filepath.Rel(targetDir, targetPath)
		if err != nil {
			return err
		}
		targetRel = filepath.ToSlash(targetRel)

		if isProvisionerOwnedFile(relPath) {
			if parentRel := path.Dir(targetRel); parentRel != "." {
				if err := hcDir.MkdirAll(parentRel, 0o755); err != nil {
					return err
				}
			}
			return seedHarnessConfigFile(sourceFS, sourcePath, relPath, targetPath, force)
		}

		return manifest.seedBundledFile(sourceFS, sourcePath, relPath, targetRel, targetPath)
	})
	if err != nil {
		return err
	}

	if err := manifest.save(); err != nil {
		return fmt.Errorf("failed to write harness-config seed manifest: %w", err)
	}
	return nil
}

// SeedAllHarnessConfigsFromEmbed walks the top-level embed FS, discovers
// harness subdirectories, and calls SeedHarnessConfigFromDir for each.
func SeedAllHarnessConfigsFromEmbed(harnessConfigsDir string, rootFS fs.FS, force bool) error {
	entries, err := fs.ReadDir(rootFS, ".")
	if err != nil {
		return fmt.Errorf("failed to read harness embed FS: %w", err)
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		targetDir := filepath.Join(harnessConfigsDir, name)
		if err := SeedHarnessConfigFromDir(targetDir, rootFS, name, force); err != nil {
			return fmt.Errorf("failed to seed harness-config %q: %w", name, err)
		}
	}
	return nil
}

// seedFileFromGenericFS reads a file from an fs.FS and writes it to targetPath
// safely via scionfs without following symlinks.
func seedFileFromGenericFS(srcFS fs.FS, basePath, fileName, targetPath string, force, alwaysOverwrite bool) error {
	data, err := fs.ReadFile(srcFS, filepath.ToSlash(filepath.Join(basePath, fileName)))
	if err != nil {
		return nil
	}

	parentDir := filepath.Dir(targetPath)
	leaf := filepath.Base(targetPath)
	d, err := openCreateScionDir(parentDir, 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return fmt.Errorf("failed to open target directory for %s: %w", targetPath, err)
	}
	defer func() { _ = d.Close() }()

	if force || alwaysOverwrite {
		if err := d.WriteFileAtomic(leaf, data, 0o644); err != nil {
			return fmt.Errorf("failed to write file %s: %w", targetPath, err)
		}
		return nil
	}

	exists, err := d.Exists(leaf)
	if err != nil {
		return fmt.Errorf("failed to check file %s: %w", targetPath, err)
	}
	if !exists {
		if err := d.WriteFileAtomic(leaf, data, 0o644); err != nil {
			return fmt.Errorf("failed to write file %s: %w", targetPath, err)
		}
	}
	return nil
}

// SeedHarnessConfigFromFS is a lower-level function that seeds from a provided embed.FS.
// Used internally and for testing.
func SeedHarnessConfigFromFS(targetDir string, embedsFS embed.FS, basePath, configDir string, force bool) error {
	homeDir := filepath.Join(targetDir, "home")

	hcDir, err := openCreateScionDir(targetDir, 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly, ExplicitMode: true})
	if err != nil {
		return fmt.Errorf("failed to create harness-config directory: %w", err)
	}
	defer func() { _ = hcDir.Close() }()

	if err := hcDir.MkdirAll("home", 0o755); err != nil {
		return fmt.Errorf("failed to create harness-config home directory: %w", err)
	}

	if configDir != "" {
		if err := hcDir.MkdirAll(path.Join("home", filepath.ToSlash(configDir)), 0o755); err != nil {
			return fmt.Errorf("failed to create config directory: %w", err)
		}
	}

	manifest := newHarnessConfigManifestSession(hcDir, targetDir, time.Now(), force)

	// Seed config.yaml
	if err := seedFileFromGenericFS(embedsFS, basePath, "config.yaml", filepath.Join(targetDir, "config.yaml"), force, true); err != nil {
		return err
	}

	// Walk and seed home files
	err = fs.WalkDir(embedsFS, basePath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		relPath, err := filepath.Rel(basePath, p)
		if err != nil {
			return err
		}

		switch relPath {
		case "config.yaml", "scion-agent.yaml":
			return nil
		}

		targetPath := mapEmbedFileToHarnessConfigPath(targetDir, homeDir, configDir, relPath)
		if targetPath == "" {
			return nil
		}

		targetRel, err := filepath.Rel(targetDir, targetPath)
		if err != nil {
			return err
		}
		targetRel = filepath.ToSlash(targetRel)

		if isProvisionerOwnedFile(relPath) {
			if parentRel := path.Dir(targetRel); parentRel != "." {
				if err := hcDir.MkdirAll(parentRel, 0o755); err != nil {
					return err
				}
			}
			return seedHarnessConfigFile(embedsFS, basePath, relPath, targetPath, force)
		}

		return manifest.seedBundledFile(embedsFS, basePath, relPath, targetRel, targetPath)
	})
	if err != nil {
		return err
	}
	return manifest.save()
}

// maxHarnessConfigFileBytes bounds a file read from an on-disk
// harness-config directory by loadHarnessConfigTier (config.yaml, the agent
// plugins sidecar).
const maxHarnessConfigFileBytes = 4 << 20

// templateTierRoot returns the trusted root and the relative path below it
// from which FindHarnessConfigDir walks the template directory tplPath: the
// project's template root (the resolved .scion directory) or the global
// directory when tplPath lies below one of them, so neither the templates
// directory nor the template directory may be a symbolic link; otherwise
// the template directory's parent, so the template directory itself may
// not be one (as Template.openDir opens a template).
func templateTierRoot(tplPath, projectPath string) (root, rel string) {
	absTpl, err := filepath.Abs(tplPath)
	if err != nil {
		return filepath.Dir(tplPath), filepath.Base(tplPath)
	}
	var roots []string
	if projectPath != "" {
		if r := projectTemplatesRoot(projectPath); r != "" {
			roots = append(roots, r)
		}
	}
	if g, err := GetGlobalDir(); err == nil {
		roots = append(roots, g)
	}
	for _, r := range roots {
		absRoot, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(absRoot, absTpl); err == nil && filepath.IsLocal(rel) {
			return absRoot, rel
		}
	}
	return filepath.Dir(absTpl), filepath.Base(absTpl)
}

// loadHarnessConfigTier loads the harness-config name from one tier of
// FindHarnessConfigDir: the directory <rel>/harness-configs/<name> below
// root (rel may be empty). Every component below root is opened without
// following a symbolic link (agenthome.OpenBelow), and config.yaml and the
// sidecar are read through it without following a link at the file either
// (regular, single-link files only). It returns nil when the tier has no
// usable directory: missing, invalid, or refused because of a
// link, which is logged with the tier only, never a path or the name.
// name must already have passed checkLookupName; the empty name finds nothing.
func loadHarnessConfigTier(root, rel, name, tier string) *HarnessConfigDir {
	if root == "" || name == "" {
		return nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	below := harnessConfigsDirName + "/" + name
	if rel != "" {
		below = filepath.ToSlash(rel) + "/" + below
	}
	home, err := agenthome.OpenBelow(absRoot, below)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			warnHarnessConfigTierRefused(tier, err)
		}
		return nil
	}
	defer func() { _ = home.Close() }()
	var refused error
	read := func(file string) ([]byte, error) {
		data, err := home.ReadFile(file, maxHarnessConfigFileBytes)
		if err != nil && !errors.Is(err, fs.ErrNotExist) && refused == nil {
			refused = err
		}
		return data, err
	}
	hcDir, err := LoadHarnessConfigFromFiles(name, filepath.Join(absRoot, filepath.FromSlash(below)), read)
	if refused != nil {
		warnHarnessConfigTierRefused(tier, refused)
		return nil
	}
	if err != nil {
		return nil
	}
	hcDir.root, hcDir.rel = absRoot, below
	return hcDir
}

// OpenDir opens the harness-config directory for reading or copying from.
// A directory found by FindHarnessConfigDir or ResolveHarnessConfigDir, whose
// Path still names that directory, is reopened from the trusted root it was
// found from, every component from there down opened without following a
// symbolic link (agenthome.OpenBelow), so it is the directory that was
// loaded. Otherwise (no root recorded, or Path changed since the lookup) the
// directory Path names is opened without following a link, below its
// parent, the way Template.openDir does. A missing directory
// satisfies errors.Is(err, fs.ErrNotExist).
func (d *HarnessConfigDir) OpenDir() (*agenthome.Home, error) {
	clean := filepath.Clean(d.Path)
	if d.Path == "" || clean == "." || clean == string(filepath.Separator) {
		return nil, fs.ErrNotExist
	}
	// The trusted root is used only while Path still names the directory it
	// was found as; a Path changed since is opened on its own, below its
	// parent, still without following a link.
	if d.root != "" && filepath.Join(d.root, filepath.FromSlash(d.rel)) == clean {
		return agenthome.OpenBelow(d.root, d.rel)
	}
	return agenthome.OpenBelow(filepath.Dir(clean), filepath.Base(clean))
}

// warnHarnessConfigTierRefused logs that a harness-config directory in tier
// was skipped because a component or file on its path is a symbolic link or
// not a plain file. The message names the tier only.
func warnHarnessConfigTierRefused(tier string, err error) {
	reason := "a file in the directory is not a plain regular file"
	switch {
	case errors.Is(err, agenthome.ErrLinkComponent):
		reason = "a directory on its path is a symbolic link"
	case errors.Is(err, agenthome.ErrNotDirectory):
		reason = "a component of its path is not a directory"
	}
	slog.Warn("harness-config directory skipped", "tier", tier, "reason", reason)
}
