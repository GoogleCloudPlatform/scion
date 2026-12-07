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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// BootstrapTemplatesFromDir imports or updates local templates from a directory
// into the Hub's database and storage. On first run it imports all templates;
// on subsequent runs it detects changed templates (by content hash) and
// re-uploads only those that differ from the database version.
func (s *Server) BootstrapTemplatesFromDir(ctx context.Context, templatesDir string) error {
	// Check if the directory exists
	info, err := os.Stat(templatesDir)
	if err != nil || !info.IsDir() {
		s.templateLog.Debug("template bootstrap: directory not found, skipping", "dir", templatesDir)
		return nil
	}

	// Check that storage is configured
	stor := s.GetStorage()
	if stor == nil {
		s.templateLog.Warn("template bootstrap: no storage backend configured, skipping")
		return nil
	}

	// Scan the directory for template subdirectories
	entries, err := os.ReadDir(templatesDir)
	if err != nil {
		return err
	}

	// Seeded-built-ins ledger (ptone/scion#3544): a deleted built-in stays
	// deleted even though UpdateDefaultTemplates re-materializes it on disk.
	// If the ledger cannot be loaded, fail closed for built-ins only: no
	// missing built-in is created, but user dirs are still imported and
	// existing rows still synced. The load error is returned at the end.
	ledger, loadErr := s.loadBuiltinSeedLedger(ctx)
	if loadErr != nil {
		loadErr = fmt.Errorf("template bootstrap: %w", loadErr)
		s.templateLog.Error("template bootstrap: cannot load built-in seed ledger; not creating missing built-ins this run",
			"error", loadErr)
		ledger = newFailClosedBuiltinSeedLedger()
	}
	const kind = storage.ResourceKindTemplate

	importHashes, hashLoadErr := s.loadBootstrapImportHashes(ctx)
	if hashLoadErr != nil {
		s.templateLog.Warn("template bootstrap: cannot load last-import hashes; overwrite warnings will be conservative",
			"error", hashLoadErr)
		importHashes = newFailClosedBootstrapImportHashes()
	}

	imported, updated := 0, 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()
		templatePath := filepath.Join(templatesDir, name)
		slug := api.Slugify(name)

		// Check if this template already exists in the database
		existing, err := s.store.GetTemplateBySlug(ctx, slug, string(store.TemplateScopeGlobal), "")
		if err != nil && err != store.ErrNotFound {
			s.templateLog.Warn("template bootstrap: failed to look up template, skipping",
				"template", name, "error", err)
			continue
		}

		builtin := isBuiltinName(kind, slug)
		if existing == nil {
			if builtin && ledger.Seen(kind, slug) {
				s.templateLog.Info("template bootstrap: built-in previously deleted; not re-seeding",
					"template", name)
				continue
			}
			// New template — import it
			_, importedHash, err := s.templateStore().Bootstrap(ctx, name, templatePath, store.TemplateScopeGlobal, "", "", false)
			if err != nil {
				s.templateLog.Warn("template bootstrap: failed to import template, skipping",
					"template", name, "error", err)
				continue
			}
			importHashes.Set(kind, slug, importedHash)
			if builtin {
				ledger.Mark(kind, slug)
			}
			imported++
		} else {
			// A row exists, so the name counts as seeded even if the
			// sync below fails (same rule as the hosted path).
			if builtin {
				ledger.Mark(kind, slug)
			}
			// Existing template — check if local files have changed
			oldHash := existing.ContentHash
			changed, newHash, err := s.templateStore().Bootstrap(ctx, existing.Name, templatePath, existing.Scope, existing.ScopeID, "", false)
			if err != nil {
				s.templateLog.Warn("template bootstrap: failed to sync template, skipping",
					"template", name, "error", err)
				continue
			}
			lastImportHash, hasMarker := importHashes.Get(kind, slug)
			if changed {
				updated++
				if newHash != oldHash && shouldWarnBootstrapOverwrite(oldHash, lastImportHash, hasMarker) {
					warnBootstrapOverwrite(s.templateLog, "template", name, existing.ID, templatePath, oldHash, newHash, lastImportHash)
				}
			}
			importHashes.Set(kind, slug, newHash)
		}
	}

	if imported > 0 || updated > 0 {
		s.templateLog.Info("template bootstrap: sync complete",
			"imported", imported, "updated", updated)
	}

	if err := s.saveBootstrapImportHashes(ctx, importHashes); err != nil {
		s.templateLog.Warn("template bootstrap: failed to save last-import hashes", "error", err)
	}

	if loadErr != nil {
		return loadErr
	}
	return s.saveBuiltinSeedLedger(ctx, ledger)
}

// syncExistingTemplate re-uploads a local template directory into the Hub's
// storage and updates the database record. When force is true (e.g. an
// explicit re-import from a remote URL), it always re-uploads all files and
// reconciles the storage backend by deleting any objects under the template's
// storage prefix that are not in the new manifest. When force is false (e.g.
// the periodic bootstrap-from-disk path on hub start), it short-circuits if
// the aggregate content hash already matches what is stored. The bool return
// reports whether the resulting ContentHash differed from what was previously
// stored.
//
// This now delegates to the shared ResourceStore (§7.3); the template-specific
// behavior (the commit through commitTemplateFiles, re-derivation of an
// unchanged template, bundled harness-config import) lives in
// templatePersistence.
func (s *Server) syncExistingTemplate(ctx context.Context, existing *store.Template, templatePath string, force bool) (bool, error) {
	changed, _, err := s.templateStore().Bootstrap(ctx, existing.Name, templatePath, existing.Scope, existing.ScopeID, "", force)
	return changed, err
}

// bootstrapSingleTemplate imports one local template directory into the
// Hub's database and storage backend under the given scope and projectID.
// For global templates pass store.TemplateScopeGlobal and "".
func (s *Server) bootstrapSingleTemplate(ctx context.Context, name, templatePath, scope, projectID string) error {
	_, _, err := s.templateStore().Bootstrap(ctx, name, templatePath, scope, projectID, "", false)
	return err
}

// inferHarnessFromName guesses the harness type from a name string.
func inferHarnessFromName(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "claude"):
		return "claude"
	case strings.Contains(lower, "gemini"):
		return "gemini-cli"
	case strings.Contains(lower, "opencode"):
		return "opencode"
	case strings.Contains(lower, "codex"):
		return "codex"
	default:
		return ""
	}
}

// importTemplateHarnessConfigs imports harness-configs bundled inside a
// template's harness-configs/ subdirectory into the Hub's harness-config store.
// Configs are scoped to match the template's scope (global or project).
//
// Everything comes from the template's collected directory cd: a
// subdirectory is imported only if collection recorded files under it (a
// link, which collection skips, is never followed); harness-configs/ and the
// subdirectory must be real directories inside cd's root; and its
// config.yaml (and agent-plugins sidecar) are read through cd's root,
// verified against the collected entries. Each subdirectory's own bootstrap
// collects it again and must open its root at that same subdirectory of cd's
// root (ResourceStore.within).
func (s *Server) importTemplateHarnessConfigs(ctx context.Context, cd *collectedDir, scope, scopeID string) {
	s.importTemplateHarnessConfigsWithOptions(ctx, cd, scope, scopeID, false)
}

func (s *Server) importTemplateHarnessConfigsWithOptions(ctx context.Context, cd *collectedDir, scope, scopeID string, createOnly bool) {
	const hcPrefix = "harness-configs"
	names := cd.subdirs(hcPrefix)
	if len(names) == 0 {
		return
	}

	if s.GetStorage() == nil {
		return
	}

	hcScope := store.HarnessConfigScopeGlobal
	if scope == string(store.TemplateScopeProject) {
		hcScope = store.HarnessConfigScopeProject
	}

	for _, name := range names {
		rel := hcPrefix + "/" + name
		if err := cd.realSubdir(rel); err != nil {
			s.templateLog.Warn("template harness-config import: not a directory inside the template, skipping",
				"config", name, "error", err)
			continue
		}
		dirPath := filepath.Join(cd.dir, filepath.FromSlash(rel))
		slug := api.Slugify(name)
		if slug == config.ShellHarnessConfigName {
			s.templateLog.Warn("template harness-config import: skipping reserved shell harness-config directory",
				"config", name, "dir", dirPath)
			continue
		}

		hcDirCfg, err := config.LoadHarnessConfigFromFiles(name, dirPath, func(file string) ([]byte, error) {
			return cd.read(rel + "/" + file)
		})
		if err != nil {
			s.templateLog.Debug("template harness-config import: failed to load config, skipping",
				"config", name, "error", err)
			continue
		}

		existing, err := s.store.GetHarnessConfigBySlug(ctx, slug, hcScope, scopeID)
		if err != nil && err != store.ErrNotFound {
			continue
		}

		rs := s.harnessConfigStore(hcDirCfg.Config.Harness)
		rs.within, rs.withinPath = cd, rel
		if existing == nil {
			if _, _, err := rs.Bootstrap(ctx, name, dirPath, hcScope, scopeID, "", false); err != nil {
				s.templateLog.Warn("template harness-config import: failed to import, skipping",
					"config", name, "error", err)
				continue
			}
			s.templateLog.Info("template harness-config import: imported config",
				"config", name, "harness", hcDirCfg.Config.Harness, "scope", hcScope)
		} else if !createOnly {
			if _, _, err := rs.Bootstrap(ctx, existing.Name, dirPath, existing.Scope, existing.ScopeID, "", false); err != nil {
				s.templateLog.Warn("template harness-config import: failed to sync, skipping",
					"config", name, "error", err)
			}
		}
	}
}
