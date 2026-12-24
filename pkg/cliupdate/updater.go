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

package cliupdate

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

// ErrDowngradeRefused is returned when a target version is older than the
// current binary and neither --allow-downgrade nor interactive confirmation
// approved it.
var ErrDowngradeRefused = errors.New("downgrade refused")

// UpdateOptions configures an Updater.Run or Updater.Rollback invocation.
type UpdateOptions struct {
	CurrentVersion string
	CurrentDate    time.Time // optional build/publish timestamp for cross-channel ordering
	Config         *EffectiveConfig
	Source         UpdateSource // optional; derived from Config when nil
	UpdateDir      string       // ~/.scion/update
	TargetPath     string       // resolved executable path; ResolveExecutable() when empty
	GOOS           string       // defaults to runtime.GOOS
	GOARCH         string       // defaults to runtime.GOARCH

	CheckOnly      bool
	DryRun         bool
	AllowDowngrade bool
	Yes            bool
	ForceReplace   bool

	// ConfirmDowngrade is an optional interactive prompt called ONLY when
	// !AllowDowngrade and !Yes. Returning (true, nil) permits the downgrade.
	// Note: --yes alone NEVER bypasses --allow-downgrade.
	ConfirmDowngrade func(current, target string) (bool, error)

	// ConfirmApply is an optional interactive confirmation before replacing the
	// binary when !Yes.
	ConfirmApply func(current, target, source string) (bool, error)

	Verifier *Verifier
}

// Result is the structured outcome returned by Update / Check / Rollback.
type Result struct {
	Action          string   `json:"action"`
	Source          string   `json:"source,omitempty"`
	Channel         string   `json:"channel,omitempty"`
	CurrentVersion  string   `json:"currentVersion"`
	TargetVersion   string   `json:"targetVersion,omitempty"`
	CompareClass    string   `json:"compareClass,omitempty"`
	UpdateAvailable bool     `json:"updateAvailable"`
	Applied         bool     `json:"applied"`
	DryRun          bool     `json:"dryRun,omitempty"`
	Verified        string   `json:"verified,omitempty"`
	Signed          bool     `json:"signed"`
	ArchiveSHA256   string   `json:"archiveSha256,omitempty"`
	ReleaseURL      string   `json:"releaseUrl,omitempty"`
	BackupPath      string   `json:"backupPath,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
}

// Check resolves the configured source and compares the target against
// opts.CurrentVersion without downloading or modifying any binary.
func Check(ctx context.Context, opts UpdateOptions) (*Result, error) {
	src, err := resolveUpdateSource(opts)
	if err != nil {
		return nil, err
	}
	goos, goarch := opts.GOOS, opts.GOARCH
	if goos == "" || goarch == "" {
		defOS, defArch := currentPlatform()
		if goos == "" {
			goos = defOS
		}
		if goarch == "" {
			goarch = defArch
		}
	}

	req := ResolveRequest{
		CurrentVersion: opts.CurrentVersion,
		Channel:        opts.Config.Channel,
		Pin:            opts.Config.Pin,
		Version:        opts.Config.Version,
		GOOS:           goos,
		GOARCH:         goarch,
	}
	rel, err := src.Resolve(ctx, req)
	if err != nil {
		return nil, err
	}

	cls := compareRelease(opts, rel)
	res := &Result{
		Action:          "check",
		Source:          rel.Source,
		Channel:         rel.Channel,
		CurrentVersion:  opts.CurrentVersion,
		TargetVersion:   rel.Tag,
		CompareClass:    string(cls),
		UpdateAvailable: isUpdateAvailable(cls, opts.Config),
		ReleaseURL:      rel.ReleaseURL,
		Signed:          false,
	}
	if res.ReleaseURL == "" && rel.Source == SourceGitHub {
		res.ReleaseURL = fmt.Sprintf("https://github.com/%s/releases/tag/%s", opts.Config.GitHubRepo, rel.Tag)
	}
	return res, nil
}

// Run executes the full CLI update workflow (check, pre-flight, download,
// verify, self-check, atomic swap).
func Run(ctx context.Context, opts UpdateOptions) (*Result, error) {
	if opts.CheckOnly {
		return Check(ctx, opts)
	}

	src, err := resolveUpdateSource(opts)
	if err != nil {
		return nil, err
	}
	goos, goarch := opts.GOOS, opts.GOARCH
	if goos == "" || goarch == "" {
		defOS, defArch := currentPlatform()
		if goos == "" {
			goos = defOS
		}
		if goarch == "" {
			goarch = defArch
		}
	}

	targetPath := opts.TargetPath
	if targetPath == "" {
		targetPath, err = ResolveExecutable()
		if err != nil {
			return nil, err
		}
	}

	// Run package-manager and writability pre-flight checks before downloading when replacing the binary.
	if !opts.DryRun {
		if pm := DetectPackageManager(targetPath, goos); pm != nil && !opts.ForceReplace {
			return nil, fmt.Errorf("%w (%s): run %q instead (or pass --force-replace to override)", ErrPackageManagerManaged, pm.Name, pm.UpgradeCommand)
		}
		if err := CheckDirWritable(filepath.Dir(targetPath)); err != nil {
			return nil, err
		}
	}

	// Resolve release from configured source.
	rel, err := src.Resolve(ctx, ResolveRequest{
		CurrentVersion: opts.CurrentVersion,
		Channel:        opts.Config.Channel,
		Pin:            opts.Config.Pin,
		Version:        opts.Config.Version,
		GOOS:           goos,
		GOARCH:         goarch,
	})
	if err != nil {
		return nil, err
	}

	cls := compareRelease(opts, rel)
	if cls == update.ClassSame && !opts.DryRun {
		return &Result{
			Action:          "up-to-date",
			Source:          rel.Source,
			Channel:         rel.Channel,
			CurrentVersion:  opts.CurrentVersion,
			TargetVersion:   rel.Tag,
			CompareClass:    string(cls),
			UpdateAvailable: false,
			Applied:         false,
			Signed:          false,
		}, nil
	}

	// Downgrade and unknown-order guard: --yes alone MUST NOT bypass --allow-downgrade.
	if cls.IsDowngrade() || cls == update.ClassUnknown {
		if err := checkDowngradeAllowed(opts, rel.Tag, cls); err != nil {
			return nil, err
		}
	}

	if !opts.DryRun && !opts.Yes && opts.ConfirmApply != nil {
		ok, err := opts.ConfirmApply(opts.CurrentVersion, rel.Tag, rel.Source)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("update cancelled by user")
		}
	}

	// Acquire exclusive lock on ~/.scion/update/update.lock.
	updateTree, lock, err := AcquireUpdateLock(opts.UpdateDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		lock.Unlock()
		_ = updateTree.Close()
	}()

	runID, err := randomHex(8)
	if err != nil {
		return nil, fmt.Errorf("generate staging run id: %w", err)
	}
	stagingRelDir := filepath.Join(stagingSubdir, runID)
	stagingRunAbs := filepath.Join(updateTree.Anchor(), stagingRelDir)
	defer func() {
		_ = RemoveDirSafe(updateTree.Anchor(), stagingRunAbs)
	}()

	verifier := opts.Verifier
	if verifier == nil {
		verifier = &Verifier{}
	}
	verified, err := verifier.VerifyAndStage(ctx, src, rel, updateTree, stagingRelDir, BinaryNameFor(goos))
	if err != nil {
		return nil, err
	}

	res := &Result{
		Action:          "update",
		Source:          rel.Source,
		Channel:         rel.Channel,
		CurrentVersion:  opts.CurrentVersion,
		TargetVersion:   rel.Tag,
		CompareClass:    string(cls),
		UpdateAvailable: isUpdateAvailable(cls, opts.Config),
		DryRun:          opts.DryRun,
		Verified:        "sha256",
		Signed:          verified.Signed,
		ArchiveSHA256:   verified.ArchiveSHA256,
	}

	if opts.DryRun {
		res.Action = "dry-run"
		res.Applied = false
		return res, nil
	}

	backupName, backupSHA, err := atomicReplace(
		ctx,
		targetPath,
		verified.StagedBinaryPath,
		updateTree,
		opts.CurrentVersion,
		rel.Tag,
		verifier.runSelfCheck,
	)
	if err != nil {
		return nil, err
	}

	st := &UpdateState{
		PreviousVersion:    opts.CurrentVersion,
		PreviousBackupName: backupName,
		PreviousSHA256:     backupSHA,
		TargetPath:         targetPath,
		UpdatedAt:          time.Now().UTC(),
	}
	if err := writeState(updateTree, st); err != nil {
		return nil, err
	}

	// Retain 1 previous binary.
	pruneOldBackups(updateTree.Anchor(), filepath.Join(updateTree.Anchor(), backupSubdir), backupName)

	res.Applied = true
	res.BackupPath = filepath.Join(updateTree.Anchor(), backupSubdir, backupName)
	return res, nil
}

// Rollback restores the previous CLI binary recorded in ~/.scion/update/state.json.
func Rollback(ctx context.Context, opts UpdateOptions) (*Result, error) {
	goos := opts.GOOS
	if goos == "" {
		goos, _ = currentPlatform()
	}

	targetPath := opts.TargetPath
	if targetPath == "" {
		var err error
		targetPath, err = ResolveExecutable()
		if err != nil {
			return nil, err
		}
	}

	if pm := DetectPackageManager(targetPath, goos); pm != nil && !opts.ForceReplace {
		return nil, fmt.Errorf("%w (%s): run %q instead (or pass --force-replace to override)", ErrPackageManagerManaged, pm.Name, pm.UpgradeCommand)
	}
	if err := CheckDirWritable(filepath.Dir(targetPath)); err != nil {
		return nil, err
	}

	updateTree, lock, err := AcquireUpdateLock(opts.UpdateDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		lock.Unlock()
		_ = updateTree.Close()
	}()

	st, err := readState(updateTree)
	if err != nil {
		return nil, err
	}
	if st.PreviousBackupName == "" || st.PreviousSHA256 == "" {
		return nil, ErrNoBackup
	}
	if st.TargetPath != "" && st.TargetPath != targetPath && !opts.ForceReplace {
		return nil, fmt.Errorf("backup recorded target path %q does not match current executable %q; pass --force-replace to override", st.TargetPath, targetPath)
	}
	if err := pathcanon.ValidName(st.PreviousBackupName); err != nil {
		return nil, fmt.Errorf("invalid backup filename in state.json: %w", err)
	}

	backupAbs := filepath.Join(updateTree.Anchor(), backupSubdir, st.PreviousBackupName)
	ok, err := pathcanon.Within(filepath.Join(updateTree.Anchor(), backupSubdir), backupAbs)
	if err != nil || !ok {
		return nil, fmt.Errorf("backup path escapes backup directory")
	}

	actualSHA, err := sha256File(backupAbs)
	if err != nil {
		return nil, fmt.Errorf("read backup binary: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(actualSHA), []byte(st.PreviousSHA256)) != 1 {
		return nil, fmt.Errorf("%w: backup binary hash mismatch (got %s, want %s)", ErrChecksumMismatch, actualSHA, st.PreviousSHA256)
	}

	if err := makeExecutable(backupAbs); err != nil {
		return nil, fmt.Errorf("mark backup binary executable: %w", err)
	}

	verifier := opts.Verifier
	if verifier == nil {
		verifier = &Verifier{}
	}
	if err := verifier.runSelfCheck(ctx, backupAbs, st.PreviousVersion); err != nil {
		return nil, fmt.Errorf("backup binary self-check failed: %w", err)
	}

	newBackupName, newBackupSHA, err := atomicReplace(
		ctx,
		targetPath,
		backupAbs,
		updateTree,
		opts.CurrentVersion,
		st.PreviousVersion,
		verifier.runSelfCheck,
	)
	if err != nil {
		return nil, err
	}

	newState := &UpdateState{
		PreviousVersion:    opts.CurrentVersion,
		PreviousBackupName: newBackupName,
		PreviousSHA256:     newBackupSHA,
		TargetPath:         targetPath,
		UpdatedAt:          time.Now().UTC(),
	}
	if err := writeState(updateTree, newState); err != nil {
		return nil, err
	}
	pruneOldBackups(updateTree.Anchor(), filepath.Join(updateTree.Anchor(), backupSubdir), newBackupName)

	return &Result{
		Action:         "rollback",
		CurrentVersion: opts.CurrentVersion,
		TargetVersion:  st.PreviousVersion,
		Applied:        true,
		Verified:       "sha256",
		Signed:         false,
		BackupPath:     filepath.Join(updateTree.Anchor(), backupSubdir, newBackupName),
	}, nil
}

func resolveUpdateSource(opts UpdateOptions) (UpdateSource, error) {
	if opts.Source != nil {
		return opts.Source, nil
	}
	return NewSource(opts.Config)
}

func compareRelease(opts UpdateOptions, rel *ResolvedRelease) update.Class {
	return update.CompareRefs(
		update.Ref{Version: opts.CurrentVersion, Date: opts.CurrentDate},
		update.Ref{Version: rel.Tag, Date: rel.PublishedAt},
	)
}

func isUpdateAvailable(cls update.Class, cfg *EffectiveConfig) bool {
	explicitTarget := cfg != nil && (cfg.Version != "" || cfg.Pin != "")
	return cls == update.ClassUpgrade || cls == update.ClassSwitchNewer || cls == update.ClassUnknown || (explicitTarget && cls != update.ClassSame)
}

func checkDowngradeAllowed(opts UpdateOptions, targetTag string, cls update.Class) error {
	if opts.AllowDowngrade {
		return nil
	}
	// --yes alone MUST NOT bypass --allow-downgrade.
	if opts.Yes || opts.ConfirmDowngrade == nil {
		if cls == update.ClassUnknown {
			return fmt.Errorf("%w: cannot determine version order between current %s and target %s; pass --allow-downgrade to permit replacing",
				ErrDowngradeRefused, SanitizeVersionForDisplay(opts.CurrentVersion), SanitizeVersionForDisplay(targetTag))
		}
		return fmt.Errorf("%w: target %s is older than current %s; pass --allow-downgrade to permit downgrading",
			ErrDowngradeRefused, SanitizeVersionForDisplay(targetTag), SanitizeVersionForDisplay(opts.CurrentVersion))
	}
	ok, err := opts.ConfirmDowngrade(opts.CurrentVersion, targetTag)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: version change from %s to %s declined",
			ErrDowngradeRefused, SanitizeVersionForDisplay(opts.CurrentVersion), SanitizeVersionForDisplay(targetTag))
	}
	return nil
}
