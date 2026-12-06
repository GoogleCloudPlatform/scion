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

//go:build unix

package brokerlayout

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/GoogleCloudPlatform/scion/internal/writesonread"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/util/filelock"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

const (
	// brokerLayoutLockName is the cross-process lock file inside <globalDir>
	// serializing layout repairs across broker processes (§5.2, §6.2).
	brokerLayoutLockName = ".broker-layout.lock"
	// retiredMarkerBackupName is the backup copy written inside
	// project-configs/<dirName>/.scion/ before removing the retired marker (§5.2).
	retiredMarkerBackupName = "retired-workspace-marker"
	// permRepairBatchSize bounds simultaneously open directory FDs during
	// applyPermissions so large brokers stay well below RLIMIT_NOFILE.
	permRepairBatchSize = 64
)

// brokerLayoutLockWait bounds how long Apply waits for .broker-layout.lock.
// Overridable in tests.
var brokerLayoutLockWait = 30 * time.Second

// Apply repairs Repairable findings in report under globalDir:
//  1. Private-state directory permissions first, top-down (§4.4), clearing only
//     g+w via fchmod on a freshly opened O_NOFOLLOW fd after re-verifying
//     uid, gid, and mode.
//  2. Retired regular-file .scion markers second (§5.2), under
//     <globalDir>/.broker-layout.lock: no-replace record write, no-replace
//     0600 backup, and content-verified single-link unlinkat.
//
// Apply is a no-op when internal/writesonread is active.
func Apply(globalDir string, report *Report) (*ApplyResult, error) {
	res := &ApplyResult{}
	if writesonread.Disabled() || report == nil || !report.HasRepairable() {
		return res, nil
	}

	cleanGlobal := filepath.Clean(globalDir)
	parentDir := filepath.Dir(cleanGlobal)
	baseName := filepath.Base(cleanGlobal)

	var permFindings []Finding
	var markerFindings []Finding
	for _, f := range report.Findings {
		if f.Disposition != Repairable {
			continue
		}
		switch f.Kind {
		case KindPrivateStateMode:
			permFindings = append(permFindings, f)
		case KindRetiredMarker:
			markerFindings = append(markerFindings, f)
		}
	}

	if len(permFindings) == 0 && len(markerFindings) == 0 {
		return res, nil
	}

	// Acquire .broker-layout.lock once across both permission tightening
	// (including the layout-repair-modes.jsonl read-modify-write) and marker
	// migration so concurrent broker processes sharing <globalDir> cannot race.
	lockPath := filepath.Join(cleanGlobal, brokerLayoutLockName)
	lk, err := filelock.Acquire(lockPath, 0o600, brokerLayoutLockWait)
	if err != nil {
		slog.Warn("broker layout: timed out or failed acquiring layout lock; skipping repair",
			"lock", lockPath, "error", err)
		return res, nil
	}
	defer lk.Unlock()

	// Pass 1: permissions first, top-down (§4.4).
	if len(permFindings) > 0 {
		applyPermissions(cleanGlobal, parentDir, baseName, permFindings, res)
	}

	// Pass 2: retired markers second (§5.2).
	if len(markerFindings) > 0 {
		applyMarkers(parentDir, baseName, markerFindings, res)
	}

	return res, nil
}

func applyPermissions(cleanGlobal, parentDir, baseName string, findings []Finding, res *ApplyResult) {
	// Top-down order: shorter paths (and shallower depth) first.
	sort.SliceStable(findings, func(i, j int) bool {
		di := strings.Count(findings[i].Path, string(filepath.Separator))
		dj := strings.Count(findings[j].Path, string(filepath.Separator))
		if di != dj {
			return di < dj
		}
		return findings[i].Path < findings[j].Path
	})

	euid := uint32(os.Geteuid())
	tightenedPerRoot := make(map[string]int)

	for start := 0; start < len(findings); start += permRepairBatchSize {
		end := start + permRepairBatchSize
		if end > len(findings) {
			end = len(findings)
		}
		applyPermissionsBatch(cleanGlobal, parentDir, baseName, euid, findings[start:end], tightenedPerRoot, res)
	}

	roots := make([]string, 0, len(tightenedPerRoot))
	for root := range tightenedPerRoot {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	for _, root := range roots {
		slog.Info("broker layout: tightened directories under root (g-w)",
			"root", root, "count", tightenedPerRoot[root])
	}
}

func applyPermissionsBatch(cleanGlobal, parentDir, baseName string, euid uint32, batch []Finding, tightenedPerRoot map[string]int, res *ApplyResult) {
	type verifiedDir struct {
		finding     Finding
		dir         *scionfs.Dir
		relToGlobal string
		curMode     uint32
		newMode     uint32
	}
	verified := make([]verifiedDir, 0, len(batch))
	defer func() {
		for _, v := range verified {
			_ = v.dir.Close()
		}
	}()

	for _, f := range batch {
		relToGlobal, err := filepath.Rel(cleanGlobal, f.Path)
		if err != nil || strings.HasPrefix(relToGlobal, "..") {
			f.Disposition = Unrepairable
			f.Reason = ReasonChangedDuringRepair
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}
		relFromParent := baseName
		if relToGlobal != "." {
			relFromParent = filepath.ToSlash(filepath.Join(baseName, relToGlobal))
		}

		d, err := scionfs.OpenBelow(parentDir, relFromParent, scanOnlyOptions)
		if err != nil {
			f.Disposition = Unrepairable
			f.Reason = ReasonChangedDuringRepair
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}

		info, statErr := d.Lstat(".")
		if statErr != nil {
			_ = d.Close()
			f.Disposition = Unrepairable
			f.Reason = ReasonChangedDuringRepair
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}
		st, ok := info.Sys().(*unix.Stat_t)
		if !ok || st.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = d.Close()
			f.Disposition = Unrepairable
			f.Reason = ReasonChangedDuringRepair
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}

		curMode := uint32(st.Mode & 0o7777)
		// Re-verify uid == euid, same gid, and mode & 0o022 == 0o020 (§4.4).
		if st.Uid != euid || st.Gid != f.gid || curMode&0o022 != 0o020 {
			_ = d.Close()
			f.Disposition = Unrepairable
			f.Reason = ReasonChangedDuringRepair
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}

		// Clear only g+w, preserving setgid, sticky, and all other bits.
		newMode := curMode &^ 0o020
		verified = append(verified, verifiedDir{
			finding:     f,
			dir:         d,
			relToGlobal: filepath.ToSlash(relToGlobal),
			curMode:     curMode,
			newMode:     newMode,
		})
	}

	if len(verified) == 0 {
		return
	}

	// Durably record original directory modes on disk (0600 JSONL via scionfs)
	// BEFORE applying any fchmod, only when at least one verified mode change
	// is actually about to happen.
	ts := time.Now().UTC().Format(time.RFC3339)
	records := make([]ModeRepairRecord, 0, len(verified))
	for _, v := range verified {
		records = append(records, ModeRepairRecord{
			Timestamp: ts,
			Path:      v.relToGlobal,
			OldMode:   fmt.Sprintf("%04o", v.curMode),
			NewMode:   fmt.Sprintf("%04o", v.newMode),
		})
	}
	if err := appendModeRepairLog(parentDir, baseName, records); err != nil {
		slog.Error("broker layout: failed recording pre-repair directory modes; aborting mode tightening",
			"file", filepath.Join(cleanGlobal, ModeRepairLogName), "error", err)
		for _, v := range verified {
			f := v.finding
			f.Disposition = Unrepairable
			f.Reason = ReasonRepairFailed
			res.Unrepairable = append(res.Unrepairable, f)
		}
		return
	}

	for _, v := range verified {
		f := v.finding
		if err := v.dir.SetDirMode(v.newMode); err != nil {
			f.Disposition = Unrepairable
			f.Reason = ReasonRepairFailed
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}

		res.DirsTightened++
		tightenedPerRoot[f.Root]++
		slog.Debug("broker layout: tightened private-state directory (g-w)",
			"root", f.Root, "path", f.Path, "old_mode", fmt.Sprintf("%04o", v.curMode), "new_mode", fmt.Sprintf("%04o", v.newMode))
	}
}

func appendModeRepairLog(parentDir, baseName string, records []ModeRepairRecord) error {
	if len(records) == 0 {
		return nil
	}
	gDir, err := scionfs.OpenBelow(parentDir, baseName, scionfs.Options{
		Policy:     scionfs.PolicyBrokerDelete,
		Protection: privatefs.Private,
	})
	if err != nil {
		return err
	}
	defer func() { _ = gDir.Close() }()

	var buf bytes.Buffer
	existing, err := gDir.ReadFile(ModeRepairLogName)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(existing) > 0 {
		buf.Write(existing)
		if existing[len(existing)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	for _, rec := range records {
		line, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return gDir.WriteFileAtomic(ModeRepairLogName, buf.Bytes(), 0o600)
}

func applyMarkers(parentDir, baseName string, findings []Finding, res *ApplyResult) {
	bwRel := filepath.ToSlash(filepath.Join(baseName, config.BrokerWorkspacesDir))

	for _, f := range findings {
		// Step 1: Write broker-workspaces/<slug> no-replace (skip if marker_redundant).
		if f.Reason != ReasonMarkerRedundant {
			bwDir, err := scionfs.OpenCreate(parentDir, bwRel, 0o755, scionfs.Options{
				Policy:       scionfs.PolicyPrivateState,
				MaxReadBytes: maxWorkspaceRecordBytes,
			})
			if err != nil {
				slog.Error("broker layout: failed opening broker-workspaces for marker migration",
					"slug", f.projectSlug, "error", err)
				f.Disposition = Unrepairable
				f.Reason = ReasonRepairFailed
				res.Unrepairable = append(res.Unrepairable, f)
				continue
			}

			wErr := bwDir.WriteFileNoReplace(f.projectSlug, []byte(f.projectID), 0o644)
			if wErr != nil {
				if errors.Is(wErr, fs.ErrExist) {
					existing, rErr := bwDir.ReadFile(f.projectSlug)
					_ = bwDir.Close()
					if rErr != nil || strings.TrimSpace(string(existing)) != f.projectID {
						f.Disposition = Unrepairable
						f.Reason = ReasonRecordConflict
						res.Unrepairable = append(res.Unrepairable, f)
						continue
					}
				} else {
					_ = bwDir.Close()
					f.Disposition = Unrepairable
					f.Reason = ReasonRepairFailed
					res.Unrepairable = append(res.Unrepairable, f)
					continue
				}
			} else {
				_ = bwDir.Close()
			}
		}

		// Step 2: Backup marker bytes no-replace to
		// project-configs/<dirName>/.scion/retired-workspace-marker (0600).
		cfgRel := filepath.ToSlash(filepath.Join(baseName, config.ProjectConfigsDir, f.markerDirName, config.DotScion))
		cfgDir, err := scionfs.OpenBelow(parentDir, cfgRel, scionfs.Options{
			Policy:       scionfs.PolicyPrivateState,
			MaxReadBytes: maxMarkerBytes,
		})
		if err != nil {
			slog.Error("broker layout: failed opening project-configs dir for marker backup",
				"slug", f.projectSlug, "error", err)
			f.Disposition = Unrepairable
			f.Reason = ReasonRepairFailed
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}
		if bErr := cfgDir.WriteFileNoReplace(retiredMarkerBackupName, f.markerBytes, 0o600); bErr != nil {
			if errors.Is(bErr, fs.ErrExist) {
				existing, rErr := cfgDir.ReadFile(retiredMarkerBackupName)
				_ = cfgDir.Close()
				if rErr != nil || !bytes.Equal(existing, f.markerBytes) {
					f.Disposition = Unrepairable
					f.Reason = ReasonMarkerChanged
					res.Unrepairable = append(res.Unrepairable, f)
					continue
				}
			} else {
				_ = cfgDir.Close()
				f.Disposition = Unrepairable
				f.Reason = ReasonRepairFailed
				res.Unrepairable = append(res.Unrepairable, f)
				continue
			}
		} else {
			_ = cfgDir.Close()
		}

		// Step 3: Re-open projects/<slug>, re-verify .scion is a single-link
		// regular file with byte-identical content, then unlinkat.
		projRel := filepath.ToSlash(filepath.Join(baseName, config.ProjectsDir, f.projectSlug))
		projDir, err := scionfs.OpenBelow(parentDir, projRel, scionfs.Options{
			Policy:       scionfs.PolicyBrokerDelete,
			MaxReadBytes: maxMarkerBytes,
		})
		if err != nil {
			f.Disposition = Unrepairable
			f.Reason = ReasonMarkerChanged
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}
		curBytes, rErr := projDir.ReadFile(config.DotScion)
		if rErr != nil || !bytes.Equal(curBytes, f.markerBytes) {
			_ = projDir.Close()
			f.Disposition = Unrepairable
			f.Reason = ReasonMarkerChanged
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}
		if rmErr := projDir.RemoveRegularFile(config.DotScion); rmErr != nil {
			_ = projDir.Close()
			f.Disposition = Unrepairable
			f.Reason = ReasonMarkerChanged
			res.Unrepairable = append(res.Unrepairable, f)
			continue
		}
		_ = projDir.Close()

		res.MarkersMigrated++
		res.MigratedProjects = append(res.MigratedProjects, MigratedProject{
			Slug:      f.projectSlug,
			ProjectID: f.projectID,
		})
		slog.Info("migrated retired project marker",
			"slug", f.projectSlug,
			"project_id", f.projectID,
			"backup", filepath.Join(config.ProjectConfigsDir, f.markerDirName, config.DotScion, retiredMarkerBackupName),
		)
	}
}
