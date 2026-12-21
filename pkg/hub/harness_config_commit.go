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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// harness_config_commit.go is the single commit path for a harness-config's
// files (ptone/scion#4219, TS-4a). Every writer of a harness-config's file
// manifest goes through commitHarnessConfigFiles: CLI finalize, the file
// write/upload/delete handlers, the bootstrap/import/reimport persistence
// hooks (including harness-configs bundled in a template), repair from
// storage, and harness-config and project clone. It is the only writer of
// Files, ContentHash and the derived fields (Harness and Config), and the
// derived fields come from one parser (config.ParseHarnessConfigYAML) with
// one rule: a key absent from config.yaml clears its field.
//
// Narrow writers that are not commits: archive-obsolete (status) and storage
// migration (path, legacy rows only) write through the same compare-and-swap
// (UpdateHarnessConfigContent) with the row as read
// (harnessConfigCommitPrecondition); the image status and the build
// executor's BuiltImage have their own column writers.
//
// Files are stored in the blob layout (harness_config_blobs.go,
// ptone/scion#4219 part 2).

// harnessConfigYAMLPath is the manifest path of a harness-config's own
// config file.
const harnessConfigYAMLPath = "config.yaml"

// harnessConfigIndex holds the fields derived from a harness-config's
// config.yaml.
type harnessConfigIndex struct {
	// Harness is the row's harness type: the config.yaml `harness:` key,
	// otherwise inferred from the harness-config's name. Empty when both
	// are empty; the commit then keeps the row's current Harness (the
	// column is NOT NULL and non-empty).
	Harness string
	// Config is the whole HarnessConfigData parsed from config.yaml, nil
	// when config.yaml is missing, does not parse, or sets none of its keys.
	Config *store.HarnessConfigData
}

// deriveHarnessConfigIndex derives a harness-config's index from the bytes
// of its config.yaml (with no sidecars).
func deriveHarnessConfigIndex(configYAML []byte, present bool, name string) harnessConfigIndex {
	return deriveHarnessConfigIndexWithSidecars(configYAML, present, nil, false, nil, false, nil, false, name)
}

// deriveHarnessConfigIndexWithSidecars derives a harness-config's index from
// its config.yaml, optional agent-plugins.yaml sidecar, optional usage.yaml
// sidecar, and optional model-alias-thinking-levels.yaml sidecar.
//
// Every HarnessConfigData field comes from config.yaml (plus agent-plugins.yaml
// for capabilities.agent_plugins, usage.yaml for usage, and
// model-alias-thinking-levels.yaml for modelAliasThinkingLevels), and a key
// absent from those files clears its field: there is no merge with what the
// row held. A config.yaml that does not parse is derived like a missing one
// and logged; an invalid or oversize agent-plugins.yaml degrades
// capabilities.agent_plugins to support "no" with the error as the reason; an
// invalid or oversize usage.yaml or model-alias-thinking-levels.yaml warns and
// leaves its field nil.
func deriveHarnessConfigIndexWithSidecars(configYAML []byte, present bool, sidecarYAML []byte, sidecarPresent bool, usageYAML []byte, usagePresent bool, aliasLevelsYAML []byte, aliasLevelsPresent bool, name string) harnessConfigIndex {
	var idx harnessConfigIndex
	var entry config.HarnessConfigEntry
	hasEntry := false
	if present {
		parsed, err := config.ParseHarnessConfigYAML(configYAML)
		if err != nil {
			slog.Warn("harness-config commit: config.yaml does not parse; deriving it as empty",
				"harness_config", name, "error", err)
		} else {
			entry = parsed
			idx.Harness = entry.Harness
			hasEntry = true
		}
	}
	if sidecarPresent {
		where := name + "/" + config.AgentPluginsSidecarFile
		if sidecarYAML == nil {
			config.ApplyAgentPluginsSidecarError(&entry, errTemplateObjectTooLarge, where)
		} else {
			config.ApplyAgentPluginsSidecarBytes(&entry, sidecarYAML, where)
		}
		hasEntry = true
	}
	if usagePresent {
		where := name + "/" + config.UsageSidecarFile
		if usageYAML == nil {
			config.ApplyUsageSidecarError(&entry, errTemplateObjectTooLarge, where)
		} else {
			config.ApplyUsageSidecarBytes(&entry, usageYAML, where)
		}
		if entry.UsageSidecar != nil {
			hasEntry = true
		}
	}
	if aliasLevelsPresent {
		where := name + "/" + config.ModelAliasThinkingLevelsSidecarFile
		if aliasLevelsYAML == nil {
			config.ApplyModelAliasThinkingLevelsSidecarError(&entry, errTemplateObjectTooLarge, where)
		} else {
			config.ApplyModelAliasThinkingLevelsSidecarBytes(&entry, aliasLevelsYAML, where)
		}
		if len(entry.ModelAliasThinkingLevels) > 0 {
			hasEntry = true
		}
	}
	if idx.Harness == "" {
		idx.Harness = inferHarnessFromName(name)
	}
	if hasEntry {
		idx.Config = harnessConfigDataFromEntry(entry, idx.Harness)
	}
	return idx
}

// harnessConfigDataFromEntry maps a parsed config.yaml (and sidecars) onto the
// stored HarnessConfigData. It returns nil when no field is set.
func harnessConfigDataFromEntry(entry config.HarnessConfigEntry, resolvedHarness string) *store.HarnessConfigData {
	caps := entry.DeclaredCapabilities()
	if caps != nil && caps.Harness == "" {
		caps.Harness = resolvedHarness
	}
	cfg := &store.HarnessConfigData{
		Harness:                  entry.Harness,
		Image:                    entry.Image,
		User:                     entry.User,
		Model:                    entry.Model,
		Args:                     entry.Args,
		Env:                      entry.Env,
		AuthSelectedType:         entry.AuthSelectedType,
		Secrets:                  entry.Secrets,
		ModelAliases:             entry.ModelAliases,
		ModelAliasThinkingLevels: entry.ModelAliasThinkingLevels,
		Capabilities:             caps,
		Usage:                    entry.UsageSidecar,
	}
	if entry.NoAuthConfig != nil {
		cfg.NoAuthBehavior = entry.NoAuthConfig.Behavior
	}
	// Auth metadata with no auth types declares nothing the hub evaluates.
	if entry.Auth != nil && len(entry.Auth.Types) > 0 {
		cfg.AuthMeta = entry.Auth
	}
	if reflect.ValueOf(*cfg).IsZero() {
		return nil
	}
	return cfg
}

// deriveHarnessConfigIndexFromCollected is the collected-directory variant
// of deriveHarnessConfigIndexWithSidecars (bootstrap, import): config.yaml,
// agent-plugins.yaml, and usage.yaml are read through the collected
// directory's root.
func deriveHarnessConfigIndexFromCollected(cd *collectedDir, name string) harnessConfigIndex {
	data, present, err := cd.harnessConfigYAML()
	if err != nil {
		slog.Warn("harness-config commit: cannot read config.yaml; deriving it as empty",
			"harness_config", name, "dir", cd.dir, "error", err)
		data, present = nil, false
	}
	sidecar, sidecarPresent, sidecarErr := cd.harnessConfigFile(config.AgentPluginsSidecarFile)
	if sidecarErr != nil {
		slog.Warn("harness-config commit: cannot read agent-plugins.yaml; ignoring sidecar",
			"harness_config", name, "dir", cd.dir, "error", sidecarErr)
		sidecar, sidecarPresent = nil, false
	}
	usageSidecar, usagePresent, usageErr := cd.harnessConfigFile(config.UsageSidecarFile)
	if usageErr != nil {
		slog.Warn("harness-config commit: cannot read usage.yaml; ignoring sidecar",
			"harness_config", name, "dir", cd.dir, "error", usageErr)
		usageSidecar, usagePresent = nil, false
	}
	aliasLevelsSidecar, aliasLevelsPresent, aliasLevelsErr := cd.harnessConfigFile(config.ModelAliasThinkingLevelsSidecarFile)
	if aliasLevelsErr != nil {
		slog.Warn("harness-config commit: cannot read model-alias-thinking-levels.yaml; ignoring sidecar",
			"harness_config", name, "dir", cd.dir, "error", aliasLevelsErr)
		aliasLevelsSidecar, aliasLevelsPresent = nil, false
	}
	return deriveHarnessConfigIndexWithSidecars(data, present, sidecar, sidecarPresent, usageSidecar, usagePresent, aliasLevelsSidecar, aliasLevelsPresent, name)
}

// harnessConfigIndexMatches reports whether hc's stored derived fields equal
// idx (the Harness fallback included). The configs are compared in their
// stored (JSON) form.
func harnessConfigIndexMatches(hc *store.HarnessConfig, idx harnessConfigIndex) bool {
	if idx.Harness != "" && hc.Harness != idx.Harness {
		return false
	}
	a, errA := json.Marshal(hc.Config)
	b, errB := json.Marshal(idx.Config)
	return errA == nil && errB == nil && string(a) == string(b)
}

// unusableHarnessConfigError reports a harness-config commit refused because
// config.yaml declares a provisioner that could never provision an agent.
type unusableHarnessConfigError struct {
	perr *harness.UnusableProvisionerError
}

func (e *unusableHarnessConfigError) Error() string { return e.perr.PublicMessage() }

func (e *unusableHarnessConfigError) Unwrap() error { return e.perr }

// harnessConfigLogoError reports a harness-config commit refused because its
// badge logo path, file, or image payload failed validation.
type harnessConfigLogoError struct {
	msg string
}

func (e *harnessConfigLogoError) Error() string { return e.msg }

const (
	defaultMaxImportLogoNormalizations = 32
	defaultMaxImportLogoRawBytes       = 32 << 20 // 32 MiB
)

// importLogoBudget bounds logo normalisation work across a single bulk
// bootstrap or remote import request.
type importLogoBudget struct {
	mu                sync.Mutex
	normalizations    int
	rawBytes          int64
	maxNormalizations int
	maxTotalRawBytes  int64
}

func newImportLogoBudget() *importLogoBudget {
	return &importLogoBudget{
		maxNormalizations: defaultMaxImportLogoNormalizations,
		maxTotalRawBytes:  defaultMaxImportLogoRawBytes,
	}
}

func (b *importLogoBudget) reserve(rawLen int64) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.normalizations+1 > b.maxNormalizations {
		return &harnessConfigLogoError{
			msg: fmt.Sprintf("import exceeded maximum of %d badge logo normalisations per request", b.maxNormalizations),
		}
	}
	if b.rawBytes+rawLen > b.maxTotalRawBytes {
		return &harnessConfigLogoError{
			msg: fmt.Sprintf("import exceeded maximum of %d MiB cumulative badge logo bytes per request", b.maxTotalRawBytes>>20),
		}
	}
	b.normalizations++
	b.rawBytes += rawLen
	return nil
}

// harnessConfigCommitOpts selects where a commit reads file content and how
// it persists.
type harnessConfigCommitOpts struct {
	// collected, when set, is the collected directory holding the same files
	// as the new manifest (bootstrap, import, reimport). config.yaml is read
	// from it, through its root, instead of storage, and a blob the commit is
	// missing is written from it.
	collected *collectedDir
	// content holds file contents the caller already has (the file write
	// and upload handlers), keyed by manifest path; config.yaml is read
	// from it when present.
	content map[string][]byte
	// create persists the harness-config with CreateHarnessConfig instead
	// of UpdateHarnessConfigContent (clone, project clone).
	create bool
	// copyFrom, when set, is the harness-config a clone copies missing
	// blobs from (its blobs, or its path objects for a legacy source).
	copyFrom *store.HarnessConfig
	// fromStaging makes the commit move staged uploads into blobs
	// (finalize). uploadID, when set, names the upload whose staging
	// directory holds them; without it (older clients) any staged object
	// for the path whose hash matches is used.
	fromStaging bool
	uploadID    string
	// written lists blob object paths the caller has just written for this
	// commit (the file APIs and the bootstrap upload), so they are not
	// checked again.
	written map[string]bool
	// sourceCommit is the commit SHA attested by an import or refresh caller
	// (only applied when setSourceCommit is true).
	sourceCommit    string
	setSourceCommit bool
	// logoBudget, when set, bounds cumulative logo normalisation work across
	// a single bulk bootstrap or remote import request.
	logoBudget *importLogoBudget
}

// blobOpts is the part of o the shared blob resolver reads.
func (o harnessConfigCommitOpts) blobOpts() commitOpts {
	return commitOpts{collected: o.collected, fromStaging: o.fromStaging, uploadID: o.uploadID, written: o.written}
}

// harnessConfigCommitPrecondition is the stored state a commit of hc
// requires: the content hash, layout and storage path the caller read
// (ptone/scion#4219). The storage path is in the predicate so that a commit
// computed before a storage migration moved the row cannot write the old
// path back after the migration removed the old tree, and the layout so that
// a commit that read the legacy row cannot overwrite its migration.
func harnessConfigCommitPrecondition(hc *store.HarnessConfig) store.HarnessConfigContentPrecondition {
	return store.HarnessConfigContentPrecondition{ContentHash: hc.ContentHash, Layout: hc.Layout, StoragePath: hc.StoragePath}
}

// errHarnessConfigStorageNotConfigured is returned when a commit has no
// storage.
var errHarnessConfigStorageNotConfigured = errors.New("storage not configured")

// commitHarnessConfigFiles is the single commit path for a harness-config's
// files. It:
//
//  1. makes every blob the new manifest introduces exist under the row's
//     content base (ensureBlobs): staged uploads are hashed and moved, a
//     legacy row's files are copied in, a clone's are copied from its
//     source, and a directory's files are written from it. Blobs the row as
//     read already references are not touched, so a single-file edit costs
//     a constant number of storage calls whatever the manifest's size;
//  2. refuses a config.yaml whose provisioner could never provision an
//     agent (unusableProvisionerInYAML), and on a hosted hub a
//     project-scope config.yaml naming host resources
//     (hostedHarnessConfigYAMLRefusal);
//  3. computes ContentHash;
//  4. derives Harness and Config from config.yaml (deriveHarnessConfigIndex);
//  5. writes the row once, in the blob layout: CreateHarnessConfig with
//     opts.create, otherwise UpdateHarnessConfigContent, a compare-and-swap
//     against the content hash, layout and storage path the caller read. A
//     row changed by another commit (or moved by a migration) since then
//     fails with store.ErrHarnessConfigConflict, which the HTTP handlers
//     map to 409 harness_config_conflict;
//  6. when the commit migrated a legacy row, removes the legacy tree unless
//     another harness-config shares or nests under that path.
//
// Blobs are never deleted by a commit: files dropped from the manifest stay
// for in-flight hydrations until the blob garbage collector removes them
// after its grace period (this replaces the prefix reconcile and the
// removed-file deletes of the legacy layout, ptone/scion#3170). BuiltImage
// is never written. On any error before the write, hc is left unchanged.
// Other fields the caller set on hc (Status, SourceURL, ...) are persisted
// as they are.
func (s *Server) commitHarnessConfigFiles(ctx context.Context, hc *store.HarnessConfig, next []store.TemplateFile, opts harnessConfigCommitOpts) error {
	stor := s.GetStorage()
	if stor == nil {
		return errHarnessConfigStorageNotConfigured
	}
	next = append([]store.TemplateFile(nil), next...)
	expected := harnessConfigCommitPrecondition(hc)

	if err := validateManifestFilePaths(next); err != nil {
		return err
	}
	if opts.collected != nil {
		// A bootstrap or import commit needs the collected config.yaml; it
		// is refused before any blob is written.
		if _, ok := opts.collected.entry(harnessConfigYAMLPath); !ok {
			return fmt.Errorf("harness-config commit: no config.yaml was collected for %q (missing, a link or not a regular file)", hc.Name)
		}
	}

	// 1. Make the introduced blobs exist under the content base. A legacy
	// row is its own copy source (its migration), read from its legacy
	// path.
	base := s.harnessConfigContentBase(hc)
	row := harnessConfigBlobRow(hc)
	if !row.isBlobs() {
		row.StoragePath = ""
		if len(hc.Files) > 0 || hc.StoragePath != "" {
			row.StoragePath = s.harnessConfigLegacyPath(hc)
		}
	}
	var copyFrom *blobRow
	if opts.copyFrom != nil {
		copyFrom = harnessConfigBlobRow(opts.copyFrom)
		if !copyFrom.isBlobs() {
			copyFrom.StoragePath = s.harnessConfigLegacyPath(opts.copyFrom)
		}
	}
	next, _, err := s.ensureBlobs(ctx, stor, row, copyFrom, base, next, opts.blobOpts(), s.resourceLog, "harness-config commit")
	if err != nil {
		return err
	}

	// 2. The content check.
	configYAML, present, err := s.readHarnessConfigYAML(ctx, stor, base, next, opts)
	if err != nil {
		return fmt.Errorf("harness-config commit: %w", err)
	}
	if present {
		if perr := unusableProvisionerInYAML(hc.Name, configYAML); perr != nil {
			return &unusableHarnessConfigError{perr: perr}
		}
	}
	// On a hosted hub a project-scope harness config is member content
	// (hostedHarnessConfigYAMLRefusal).
	if s.checksHostedHarnessConfig(hc.Scope) {
		if err := hostedHarnessConfigManifestRefusal(hc.Name, next); err != nil {
			return err
		}
		if err := hostedHarnessConfigYAMLRefusal(hc.Name, configYAML, present, ""); err != nil {
			return err
		}
	}
	sidecarYAML, sidecarPresent, err := s.readHarnessConfigManifestFile(ctx, stor, base, next, config.AgentPluginsSidecarFile, opts)
	if err != nil {
		return fmt.Errorf("harness-config commit: %w", err)
	}
	usageYAML, usagePresent, err := s.readHarnessConfigManifestFile(ctx, stor, base, next, config.UsageSidecarFile, opts)
	if err != nil {
		return fmt.Errorf("harness-config commit: %w", err)
	}
	aliasLevelsYAML, aliasLevelsPresent, err := s.readHarnessConfigManifestFile(ctx, stor, base, next, config.ModelAliasThinkingLevelsSidecarFile, opts)
	if err != nil {
		return fmt.Errorf("harness-config commit: %w", err)
	}

	badgeLogoPath, badgeLogoDataURI, err := resolveAndNormalizeHarnessConfigLogo(ctx, stor, base, hc, next, configYAML, present, opts)
	if err != nil {
		return err
	}

	// 3. Content hash. 4. Derived fields.
	contentHash := s.computeContentHash(next)
	idx := deriveHarnessConfigIndexWithSidecars(configYAML, present, sidecarYAML, sidecarPresent, usageYAML, usagePresent, aliasLevelsYAML, aliasLevelsPresent, hc.Name)

	// 5. One row write, in the blob layout.
	prevState := *hc
	// Only a recorded legacy path is removed after the migration: a row
	// without one never owned a tree it could prove is its own.
	migratedFrom := ""
	if !isHarnessConfigBlobLayout(hc) && !opts.create {
		migratedFrom = hc.StoragePath
	}
	hc.Files = next
	hc.ContentHash = contentHash
	hc.Config = idx.Config
	hc.BadgeLogoPath = badgeLogoPath
	hc.BadgeLogoDataURI = badgeLogoDataURI
	if idx.Harness == "" && opts.collected != nil && (!present || configYAML != nil) {
		// A bootstrap or import commit stores the harness its collected
		// config.yaml gives. Every caller validated that config.yaml before
		// collection (the schema requires a non-empty harness), so an empty
		// one means the collected file differs from what was validated: fail
		// rather than keep the harness the row was created with. A
		// config.yaml too large to parse (present, no content) keeps the
		// stored harness with the warning below, as before.
		*hc = prevState
		return fmt.Errorf("harness-config commit: the collected config.yaml of %q sets no harness and none can be inferred from the name", hc.Name)
	}
	if idx.Harness != "" {
		hc.Harness = idx.Harness
	} else {
		s.resourceLog.Warn("harness-config commit: config.yaml sets no harness and none can be inferred from the name; keeping the stored harness",
			"harness_config", hc.Name, "id", hc.ID, "harness", hc.Harness)
	}
	hc.Layout = store.HarnessConfigLayoutBlobs
	switch {
	case opts.setSourceCommit:
		hc.SourceCommit = validateSourceCommit(opts.sourceCommit)
	case opts.copyFrom != nil:
		hc.SourceCommit = ""
	case !sameManifest(prevState.Files, next):
		hc.SourceCommit = ""
	}
	if hc.StoragePath != base {
		hc.StoragePath = base
		bucket := hc.StorageBucket
		if bucket == "" {
			bucket = stor.Bucket()
		}
		hc.StorageBucket = bucket
		hc.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), bucket, base)
	}
	if opts.create {
		err = s.store.CreateHarnessConfig(ctx, hc)
	} else {
		err = s.store.UpdateHarnessConfigContent(ctx, hc, expected)
	}
	if err != nil {
		*hc = prevState
		return err
	}

	// 6. A migrated legacy row's old tree.
	if migratedFrom != "" {
		s.removeLegacyHarnessConfigTree(ctx, stor, hc, migratedFrom)
	}
	if hc.Scope == store.HarnessConfigScopeGlobal {
		refreshPackageHarnessIcons(s, ctx)
	}
	return nil
}

// resolveAndNormalizeHarnessConfigLogo validates config.yaml's logo: field on
// all scopes and, for global scope only, reads and normalises any package badge
// logo through config.NormalizeBrandAsset(config.BrandSlotHarnessIcon, ...).
func resolveAndNormalizeHarnessConfigLogo(
	ctx context.Context,
	stor storage.Storage,
	base string,
	hc *store.HarnessConfig,
	next []store.TemplateFile,
	configYAML []byte,
	present bool,
	opts harnessConfigCommitOpts,
) (string, string, error) {
	var explicitLogo string
	if present && len(configYAML) > 0 {
		// Malformed config.yaml files are already rejected by pre-collection
		// loaders (loadLocalHarnessConfigDir/CheckDir) or logged and derived
		// as empty by deriveHarnessConfigIndexWithSidecars; only extract logo:
		// when config.yaml parses cleanly.
		if parsed, err := config.ParseHarnessConfigYAML(configYAML); err == nil {
			explicitLogo = parsed.Logo
		}
	}

	var canonicalPath, declaredMIME string
	if explicitLogo != "" {
		var err error
		canonicalPath, declaredMIME, err = config.ValidateHarnessConfigLogoPath(explicitLogo)
		if err != nil {
			return "", "", &harnessConfigLogoError{msg: err.Error()}
		}
		if _, ok := templateFileByPath(next, canonicalPath); !ok {
			return "", "", &harnessConfigLogoError{
				msg: fmt.Sprintf("harness-config logo %q declared in config.yaml is missing from package", canonicalPath),
			}
		}
	}

	// Non-global scopes validate logo: syntax/presence above but never publish
	// into global branding or store normalised badge data URIs.
	if hc.Scope != store.HarnessConfigScopeGlobal {
		return "", "", nil
	}

	if canonicalPath == "" {
		for _, candidate := range config.ConventionalHarnessConfigLogoPaths {
			if _, ok := templateFileByPath(next, candidate); ok {
				var err error
				canonicalPath, declaredMIME, err = config.ValidateHarnessConfigLogoPath(candidate)
				if err != nil {
					return "", "", &harnessConfigLogoError{msg: err.Error()}
				}
				break
			}
		}
	}
	if canonicalPath == "" {
		return "", "", nil
	}

	// Fast path: unchanged blob hash on the same logo path reuses the
	// previously normalised data URI without re-decoding.
	if nextEntry, ok := templateFileByPath(next, canonicalPath); ok && nextEntry.Hash != "" {
		if prevEntry, prevOk := templateFileByPath(hc.Files, canonicalPath); prevOk &&
			hc.BadgeLogoPath == canonicalPath &&
			hc.BadgeLogoDataURI != "" &&
			prevEntry.Hash == nextEntry.Hash {
			return hc.BadgeLogoPath, hc.BadgeLogoDataURI, nil
		}
	}

	raw, err := readHarnessConfigLogoBytes(ctx, stor, base, next, canonicalPath, opts)
	if err != nil {
		return "", "", err
	}
	if err := opts.logoBudget.reserve(int64(len(raw))); err != nil {
		return "", "", err
	}
	normalized, err := config.NormalizeBrandAsset(config.BrandSlotHarnessIcon, declaredMIME, raw)
	if err != nil {
		return "", "", &harnessConfigLogoError{
			msg: fmt.Sprintf("harness-config logo %q failed normalisation: %v", canonicalPath, err),
		}
	}
	return canonicalPath, normalized.DataURL, nil
}

// readHarnessConfigLogoBytes reads the raw bytes of canonicalPath bounded to
// config.MaxBrandRawUploadBytes from opts.content, opts.collected, or storage.
func readHarnessConfigLogoBytes(
	ctx context.Context,
	stor storage.Storage,
	base string,
	next []store.TemplateFile,
	canonicalPath string,
	opts harnessConfigCommitOpts,
) ([]byte, error) {
	if data, ok := opts.content[canonicalPath]; ok {
		if len(data) > config.MaxBrandRawUploadBytes {
			return nil, &harnessConfigLogoError{
				msg: fmt.Sprintf("harness-config logo %q exceeds maximum raw size of %d MiB", canonicalPath, config.MaxBrandRawUploadBytes>>20),
			}
		}
		return data, nil
	}
	if opts.collected != nil {
		data, present, err := opts.collected.harnessConfigLogo(canonicalPath)
		if err != nil {
			if errors.Is(err, errLocalHarnessConfigLogoTooLarge) || errors.Is(err, errNotRegularLocalFile) {
				return nil, &harnessConfigLogoError{msg: err.Error()}
			}
			return nil, err
		}
		if present {
			return data, nil
		}
	}
	data, err := readHarnessConfigBlob(ctx, stor, base, next, canonicalPath, config.MaxBrandRawUploadBytes)
	switch {
	case errors.Is(err, errTemplateObjectTooLarge):
		return nil, &harnessConfigLogoError{
			msg: fmt.Sprintf("harness-config logo %q exceeds maximum raw size of %d MiB", canonicalPath, config.MaxBrandRawUploadBytes>>20),
		}
	case errors.Is(err, storage.ErrNotFound):
		return nil, &fileNotFoundError{path: canonicalPath}
	case err != nil:
		return nil, err
	}
	return data, nil
}

// readHarnessConfigYAML returns the bytes of the config.yaml the manifest
// next lists, from opts.content, opts.collected or its blob under base, in that
// order. present is false when next has no config.yaml. A file too large to
// parse is returned as present with no content.
func (s *Server) readHarnessConfigYAML(ctx context.Context, stor storage.Storage, base string, next []store.TemplateFile, opts harnessConfigCommitOpts) ([]byte, bool, error) {
	return s.readHarnessConfigManifestFile(ctx, stor, base, next, harnessConfigYAMLPath, opts)
}

func (s *Server) readHarnessConfigManifestFile(ctx context.Context, stor storage.Storage, base string, next []store.TemplateFile, filePath string, opts harnessConfigCommitOpts) ([]byte, bool, error) {
	if _, ok := templateFileByPath(next, filePath); !ok {
		return nil, false, nil
	}
	if data, ok := opts.content[filePath]; ok {
		return data, true, nil
	}
	if opts.collected != nil {
		data, present, err := opts.collected.harnessConfigFile(filePath)
		if err != nil {
			return nil, false, err
		}
		if present {
			return data, true, nil
		}
	}
	data, err := readHarnessConfigBlob(ctx, stor, base, next, filePath, maxHarnessConfigFileSize)
	switch {
	case errors.Is(err, errTemplateObjectTooLarge):
		return nil, true, nil
	case errors.Is(err, storage.ErrNotFound):
		return nil, false, &fileNotFoundError{path: filePath}
	case err != nil:
		return nil, false, err
	}
	return data, true, nil
}

// writeHarnessConfigCommitError maps a commitHarnessConfigFiles error to an
// HTTP response.
func writeHarnessConfigCommitError(w http.ResponseWriter, err error) {
	if writeInvalidFilePathError(w, err) {
		return
	}
	var notFound *fileNotFoundError
	if errors.As(err, &notFound) {
		ValidationError(w, err.Error(), nil)
		return
	}
	var mismatch *hashMismatchError
	if errors.As(err, &mismatch) {
		ValidationError(w, err.Error(), nil)
		return
	}
	var badHash *invalidFileHashError
	if errors.As(err, &badHash) {
		ValidationError(w, err.Error(), map[string]interface{}{"field": "manifest.files[].hash"})
		return
	}
	var unusable *unusableHarnessConfigError
	if errors.As(err, &unusable) {
		writeUnusableProvisioner(w, unusable.perr)
		return
	}
	var logoErr *harnessConfigLogoError
	if errors.As(err, &logoErr) {
		ValidationError(w, logoErr.msg, nil)
		return
	}
	if writeHostedHarnessConfigRefusal(w, err) {
		return
	}
	if errors.Is(err, errHarnessConfigStorageNotConfigured) {
		RuntimeError(w, "Storage not configured")
		return
	}
	if errors.Is(err, store.ErrHarnessConfigConflict) {
		writeError(w, http.StatusConflict, ErrCodeHarnessConfigConflict,
			"harness config was changed by another commit; re-read it and retry", nil)
		return
	}
	writeErrorFromErr(w, err, "")
}

// effectiveHarnessConfigImage is the image to show and check for hc: the
// image the build executor last built (BuiltImage) when set, otherwise the
// config.yaml image (Config.Image).
func effectiveHarnessConfigImage(hc *store.HarnessConfig) string {
	if hc == nil {
		return ""
	}
	if hc.BuiltImage != "" {
		return hc.BuiltImage
	}
	if hc.Config != nil {
		return hc.Config.Image
	}
	return ""
}
