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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"path/filepath"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

const harnessConfigSeedManifestVersion = 1

type harnessConfigSeedManifest struct {
	Version int               `json:"version"`
	Files   map[string]string `json:"files"`
}

type seedManifestState int

const (
	manifestAbsent seedManifestState = iota
	manifestLoaded
	manifestCorrupt
)

type bundledFileRefresh int

const (
	bundledFileUnchanged bundledFileRefresh = iota
	bundledFileCreated
	bundledFileRefreshed
	bundledFileColdStartRefreshed
	bundledFileLocalEditPreserved
	bundledFileUserCreatedPreserved
	bundledFileCorruptManifestPreserved
	bundledFileUserManaged
)

type bundledFileInspection struct {
	outcome     bundledFileRefresh
	bundleHash  string
	prevHash    string
	currentData []byte
	mode        fs.FileMode
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func loadHarnessConfigSeedManifest(hcDir *scionfs.Dir) (harnessConfigSeedManifest, seedManifestState) {
	info, err := hcDir.Lstat(HarnessConfigSeedManifestFile)
	if errors.Is(err, fs.ErrNotExist) {
		return harnessConfigSeedManifest{
			Version: harnessConfigSeedManifestVersion,
			Files:   make(map[string]string),
		}, manifestAbsent
	}
	if err != nil || !info.Mode().IsRegular() {
		return harnessConfigSeedManifest{}, manifestCorrupt
	}
	data, err := hcDir.ReadFile(HarnessConfigSeedManifestFile)
	if err != nil {
		return harnessConfigSeedManifest{}, manifestCorrupt
	}
	var m harnessConfigSeedManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return harnessConfigSeedManifest{}, manifestCorrupt
	}
	if m.Version != harnessConfigSeedManifestVersion {
		return harnessConfigSeedManifest{}, manifestCorrupt
	}
	if m.Files == nil {
		m.Files = make(map[string]string)
	}
	return m, manifestLoaded
}

// inspectBundledFile evaluates the 3-way refresh decision for one non-skipped,
// non-provisioner bundled file (such as dialect.yaml or home/*) without
// writing to disk. Symlinks and non-regular files are never followed.
func inspectBundledFile(hcDir *scionfs.Dir, targetRel string, bundledData []byte, state seedManifestState, prevFiles map[string]string) (bundledFileInspection, error) {
	bundleHash := sha256Digest(bundledData)
	info, err := hcDir.Lstat(targetRel)
	if errors.Is(err, fs.ErrNotExist) {
		return bundledFileInspection{
			outcome:    bundledFileCreated,
			bundleHash: bundleHash,
			mode:       0o644,
		}, nil
	}
	if errors.Is(err, scionfs.ErrSymlink) || errors.Is(err, scionfs.ErrNotRegular) {
		return bundledFileInspection{
			outcome:    bundledFileUserManaged,
			bundleHash: bundleHash,
		}, nil
	}
	if err != nil {
		return bundledFileInspection{}, fmt.Errorf("stat %s: %w", targetRel, err)
	}
	if !info.Mode().IsRegular() {
		return bundledFileInspection{
			outcome:    bundledFileUserManaged,
			bundleHash: bundleHash,
		}, nil
	}

	currentData, err := hcDir.ReadFile(targetRel)
	if err != nil {
		if errors.Is(err, scionfs.ErrSymlink) || errors.Is(err, scionfs.ErrNotRegular) {
			return bundledFileInspection{
				outcome:    bundledFileUserManaged,
				bundleHash: bundleHash,
			}, nil
		}
		return bundledFileInspection{}, fmt.Errorf("read %s: %w", targetRel, err)
	}

	diskHash := sha256Digest(currentData)
	if diskHash == bundleHash {
		return bundledFileInspection{
			outcome:    bundledFileUnchanged,
			bundleHash: bundleHash,
			mode:       info.Mode().Perm(),
		}, nil
	}

	switch state {
	case manifestCorrupt:
		return bundledFileInspection{
			outcome:    bundledFileCorruptManifestPreserved,
			bundleHash: bundleHash,
			mode:       info.Mode().Perm(),
		}, nil
	case manifestAbsent:
		return bundledFileInspection{
			outcome:     bundledFileColdStartRefreshed,
			bundleHash:  bundleHash,
			currentData: currentData,
			mode:        info.Mode().Perm(),
		}, nil
	default: // manifestLoaded
		prevHash, ok := prevFiles[targetRel]
		if !ok {
			return bundledFileInspection{
				outcome:    bundledFileUserCreatedPreserved,
				bundleHash: bundleHash,
				mode:       info.Mode().Perm(),
			}, nil
		}
		if prevHash == diskHash {
			return bundledFileInspection{
				outcome:     bundledFileRefreshed,
				bundleHash:  bundleHash,
				prevHash:    prevHash,
				currentData: currentData,
				mode:        info.Mode().Perm(),
			}, nil
		}
		return bundledFileInspection{
			outcome:    bundledFileLocalEditPreserved,
			bundleHash: bundleHash,
			prevHash:   prevHash,
			mode:       info.Mode().Perm(),
		}, nil
	}
}

// backupHarnessConfigFile writes data to
// <targetDir>/.scion-upgrade-backups/<UTC>/<targetRel> with owner-only
// permissions (0700 directories, 0600 files) so restricted local files are
// never widened when backed up. It returns both the slash-normalized relative
// path and the full on-disk path.
func backupHarnessConfigFile(hcDir *scionfs.Dir, targetDir, targetRel string, data []byte, runStamp string) (string, string, error) {
	backupRel := path.Join(HarnessConfigUpgradeBackupsDir, runStamp, filepath.ToSlash(targetRel))
	if parentRel := path.Dir(backupRel); parentRel != "." {
		if err := hcDir.MkdirAll(parentRel, 0o700); err != nil {
			return "", "", fmt.Errorf("create backup directory for %s: %w", targetRel, err)
		}
	}
	if err := hcDir.WriteFileAtomic(backupRel, data, 0o600); err != nil {
		return "", "", fmt.Errorf("write backup %s: %w", backupRel, err)
	}
	return backupRel, filepath.Join(targetDir, filepath.FromSlash(backupRel)), nil
}

// harnessConfigManifestSession tracks 3-way manifest state across a single
// SeedHarnessConfig* or UpgradeHarnessConfig walk.
type harnessConfigManifestSession struct {
	hcDir     *scionfs.Dir
	targetDir string
	state     seedManifestState
	initial   map[string]string
	updated   map[string]string
	seen      map[string]bool
	runStamp  string
	force     bool
}

func newHarnessConfigManifestSession(hcDir *scionfs.Dir, targetDir string, now time.Time, force bool) *harnessConfigManifestSession {
	m, state := loadHarnessConfigSeedManifest(hcDir)
	if state == manifestCorrupt && !force {
		slog.Warn("Harness-config seed manifest is unreadable or corrupt; preserving existing non-provisioner files",
			"path", filepath.Join(targetDir, HarnessConfigSeedManifestFile))
	}
	initial := make(map[string]string, len(m.Files))
	maps.Copy(initial, m.Files)
	return &harnessConfigManifestSession{
		hcDir:     hcDir,
		targetDir: targetDir,
		state:     state,
		initial:   initial,
		updated:   make(map[string]string, len(m.Files)),
		seen:      make(map[string]bool),
		runStamp:  now.UTC().Format("20060102T150405Z"),
		force:     force,
	}
}

func (s *harnessConfigManifestSession) record(targetRel, hash string) {
	s.seen[targetRel] = true
	if s.state == manifestCorrupt && !s.force {
		return
	}
	s.updated[targetRel] = hash
}

func (s *harnessConfigManifestSession) omit(targetRel string) {
	s.seen[targetRel] = true
	delete(s.updated, targetRel)
}

// save finalizes and atomically writes .scion-seed-manifest.json if needed.
// Entries for files removed from a newer bundle are dropped only when the file
// is also absent from disk.
func (s *harnessConfigManifestSession) save() error {
	if s.state == manifestCorrupt && !s.force {
		return nil
	}
	// Carry over entries for files that were in the prior manifest, are not in
	// the current bundle, and still exist on disk.
	if s.state == manifestLoaded {
		for rel, hash := range s.initial {
			if s.seen[rel] {
				continue
			}
			if _, err := s.hcDir.Lstat(rel); err == nil {
				s.updated[rel] = hash
			}
		}
	}
	if s.state == manifestLoaded && maps.Equal(s.initial, s.updated) {
		return nil
	}
	out := harnessConfigSeedManifest{
		Version: harnessConfigSeedManifestVersion,
		Files:   s.updated,
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal seed manifest: %w", err)
	}
	data = append(data, '\n')
	if err := s.hcDir.WriteFileAtomic(HarnessConfigSeedManifestFile, data, 0o644); err != nil {
		return fmt.Errorf("write seed manifest: %w", err)
	}
	return nil
}

// seedBundledFileWithManifest seeds or refreshes one non-config.yaml,
// non-provisioner bundled file using the 3-way manifest decision table.
func (s *harnessConfigManifestSession) seedBundledFile(srcFS fs.FS, basePath, relPath, targetRel, targetPath string) error {
	data, err := fs.ReadFile(srcFS, path.Join(filepath.ToSlash(basePath), filepath.ToSlash(relPath)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read bundled %s: %w", relPath, err)
	}

	if s.force {
		if err := seedFileFromGenericFS(srcFS, basePath, relPath, targetPath, true, false); err != nil {
			return err
		}
		s.record(targetRel, sha256Digest(data))
		return nil
	}

	insp, err := inspectBundledFile(s.hcDir, targetRel, data, s.state, s.initial)
	if err != nil {
		return err
	}

	switch insp.outcome {
	case bundledFileCreated:
		if parentRel := path.Dir(targetRel); parentRel != "." {
			if err := s.hcDir.MkdirAll(parentRel, 0o755); err != nil {
				return err
			}
		}
		if err := s.hcDir.WriteFileAtomic(targetRel, data, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", targetPath, err)
		}
		s.record(targetRel, insp.bundleHash)
	case bundledFileUnchanged:
		s.record(targetRel, insp.bundleHash)
	case bundledFileRefreshed:
		if err := s.hcDir.WriteFileAtomic(targetRel, data, insp.mode); err != nil {
			return fmt.Errorf("refresh %s: %w", targetPath, err)
		}
		slog.Info("Refreshed unmodified bundled harness-config file", "path", targetPath)
		s.record(targetRel, insp.bundleHash)
	case bundledFileColdStartRefreshed:
		_, backupPath, err := backupHarnessConfigFile(s.hcDir, s.targetDir, targetRel, insp.currentData, s.runStamp)
		if err != nil {
			return err
		}
		if err := s.hcDir.WriteFileAtomic(targetRel, data, insp.mode); err != nil {
			return fmt.Errorf("refresh %s: %w", targetPath, err)
		}
		slog.Warn("Refreshed pre-manifest bundled harness-config file after backing up prior contents",
			"path", targetPath, "backup", backupPath)
		s.record(targetRel, insp.bundleHash)
	case bundledFileLocalEditPreserved:
		slog.Info("Preserving locally modified harness-config file", "path", targetPath)
		s.record(targetRel, insp.prevHash)
	case bundledFileUserCreatedPreserved:
		slog.Warn("Preserving user-created harness-config file not tracked in seed manifest", "path", targetPath)
		s.omit(targetRel)
	case bundledFileCorruptManifestPreserved:
		slog.Warn("Preserving existing harness-config file because seed manifest is unreadable or corrupt", "path", targetPath)
	case bundledFileUserManaged:
		slog.Warn("Skipping refresh of user-managed harness-config file (symlink or non-regular file)", "path", targetPath)
		s.omit(targetRel)
	}
	return nil
}
