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

package shipper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MinSnapshotProductionDeadline is the minimum remaining context deadline
// required to start a new SQLite VACUUM INTO or export subprocess. When a
// short-budget round (such as pre_stop) has less time remaining, new snapshot
// production is skipped so final JSONL shipping is not starved and the child
// is not immediately killed.
const MinSnapshotProductionDeadline = 2 * time.Second

type snapshotMaxBytesCtxKey struct{}

type snapshotAllowedTablesCtxKey struct{}

// ErrSnapshotNoAllowlistedTables is returned by an allowlist-copy SQLite
// snapshot producer when the source database contains none of the allowlisted
// tables. The shipper treats this as a clean no-op (no empty snapshot shipped,
// no ArtifactErrors recorded) and updates the source stat fingerprint.
var ErrSnapshotNoAllowlistedTables = errors.New("shipper: sqlite database contains none of the allowlisted tables")

// WithSnapshotMaxBytes attaches the remaining temp/run byte cap to ctx so
// privilege-dropped SnapshotProducer implementations can enforce a hard OS
// RLIMIT_FSIZE ceiling in the child process.
func WithSnapshotMaxBytes(ctx context.Context, maxBytes int64) context.Context {
	return context.WithValue(ctx, snapshotMaxBytesCtxKey{}, maxBytes)
}

// SnapshotMaxBytesFromContext extracts the temp/run byte cap attached by
// WithSnapshotMaxBytes, or 0 if unset.
func SnapshotMaxBytesFromContext(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	v, _ := ctx.Value(snapshotMaxBytesCtxKey{}).(int64)
	return v
}

// WithSnapshotAllowedTables attaches a defensive copy of the allowlisted SQLite
// table names to ctx so SnapshotProducer implementations (both in-process and
// privilege-dropped) copy ONLY those tables into a fresh destination database.
func WithSnapshotAllowedTables(ctx context.Context, tables []string) context.Context {
	if len(tables) == 0 {
		return context.WithValue(ctx, snapshotAllowedTablesCtxKey{}, []string(nil))
	}
	cp := make([]string, len(tables))
	copy(cp, tables)
	return context.WithValue(ctx, snapshotAllowedTablesCtxKey{}, cp)
}

// SnapshotAllowedTablesFromContext returns a defensive copy of the allowlisted
// SQLite table names attached by WithSnapshotAllowedTables, or nil if unset.
func SnapshotAllowedTablesFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(snapshotAllowedTablesCtxKey{}).([]string)
	if len(v) == 0 {
		return nil
	}
	cp := make([]string, len(v))
	copy(cp, v)
	return cp
}

// SnapshotProducer produces a consistent point-in-time SQLite snapshot of
// srcPath at dstPath (a non-existent path inside the shipper's private 0700
// tmp directory).
type SnapshotProducer func(ctx context.Context, srcPath, dstPath string) error

// ExportRunner executes an export rule's argv template (replacing "{out}" with
// dstPath) without a shell, as the agent UID, with no secrets in the
// environment, a 60s timeout, and an output byte cap of maxBytes.
type ExportRunner func(ctx context.Context, argv []string, dstPath string, maxBytes int64) error

type sourceStatFingerprint struct {
	Size       int64
	MtimeNS    int64
	WALSize    int64
	WALMtimeNS int64
	HasWAL     bool
}

func (f sourceStatFingerprint) matchesEntry(entry *ArtifactState) bool {
	if entry == nil {
		return false
	}
	return entry.SnapshotSourceSize == f.Size &&
		entry.SnapshotSourceMtimeNS == f.MtimeNS &&
		entry.SnapshotWALSize == f.WALSize &&
		entry.SnapshotWALMtimeNS == f.WALMtimeNS &&
		entry.SnapshotHasWAL == f.HasWAL
}

func (f sourceStatFingerprint) applyToEntry(entry *ArtifactState) {
	entry.SnapshotSourceSize = f.Size
	entry.SnapshotSourceMtimeNS = f.MtimeNS
	entry.SnapshotWALSize = f.WALSize
	entry.SnapshotWALMtimeNS = f.WALMtimeNS
	entry.SnapshotHasWAL = f.HasWAL
}

func (f sourceStatFingerprint) matchesTooLargeEntry(entry *ArtifactState) bool {
	if entry == nil {
		return false
	}
	return entry.SnapshotTooLargeSourceSize == f.Size &&
		entry.SnapshotTooLargeSourceMtimeNS == f.MtimeNS &&
		entry.SnapshotTooLargeWALSize == f.WALSize &&
		entry.SnapshotTooLargeWALMtimeNS == f.WALMtimeNS &&
		entry.SnapshotTooLargeHasWAL == f.HasWAL
}

func (f sourceStatFingerprint) applyTooLargeToEntry(entry *ArtifactState, capBytes int64, runID string) {
	entry.SnapshotTooLarge = true
	entry.SnapshotTooLargeCap = capBytes
	entry.SnapshotTooLargeRunID = runID
	entry.SnapshotTooLargeSourceSize = f.Size
	entry.SnapshotTooLargeSourceMtimeNS = f.MtimeNS
	entry.SnapshotTooLargeWALSize = f.WALSize
	entry.SnapshotTooLargeWALMtimeNS = f.WALMtimeNS
	entry.SnapshotTooLargeHasWAL = f.HasWAL
}

func clearSnapshotTooLarge(entry *ArtifactState) {
	entry.SnapshotTooLarge = false
	entry.SnapshotTooLargeCap = 0
	entry.SnapshotTooLargeRunID = ""
	entry.SnapshotTooLargeSourceSize = 0
	entry.SnapshotTooLargeSourceMtimeNS = 0
	entry.SnapshotTooLargeWALSize = 0
	entry.SnapshotTooLargeWALMtimeNS = 0
	entry.SnapshotTooLargeHasWAL = false
}

func statSiblingWALNoFollow(resolvedHome, nativeRelativePath string) (size, mtimeNS int64, hasWAL bool, err error) {
	f, fi, oerr := openArtifactNoFollow(resolvedHome, nativeRelativePath+"-wal")
	if oerr != nil {
		if errors.Is(oerr, os.ErrNotExist) {
			return 0, 0, false, nil
		}
		return 0, 0, false, oerr
	}
	_ = f.Close()
	return fi.Size(), fi.ModTime().UnixNano(), true, nil
}

// hashFileSHA256Fn is a test seam wrapping hashFileSHA256 so tests can assert
// snapshot-resume hash cache hits and misses.
var hashFileSHA256Fn = hashFileSHA256

// snapshotResumeHashKey identifies a verified snapshot temp file by device,
// inode, byte size, and nanosecond mtime so resume rounds do not re-hash an
// unchanged temp file.
type snapshotResumeHashKey struct {
	Dev     uint64
	Ino     uint64
	Size    int64
	MtimeNS int64
}

type cachedSnapshotHash struct {
	key    snapshotResumeHashKey
	sha256 string
}

func makeSnapshotHashKey(fi os.FileInfo) (snapshotResumeHashKey, bool) {
	if fi == nil {
		return snapshotResumeHashKey{}, false
	}
	fid, err := fileIdentityFn(fi)
	if err != nil {
		return snapshotResumeHashKey{}, false
	}
	return snapshotResumeHashKey{
		Dev:     fid.Dev,
		Ino:     fid.Ino,
		Size:    fi.Size(),
		MtimeNS: fi.ModTime().UnixNano(),
	}, true
}

func (s *Shipper) getCachedSnapshotHash(tempName string, key snapshotResumeHashKey) (string, bool) {
	if tempName == "" {
		return "", false
	}
	s.mu.RLock()
	entry, ok := s.snapshotHashCache[tempName]
	s.mu.RUnlock()
	if !ok || entry.key != key {
		return "", false
	}
	return entry.sha256, true
}

func (s *Shipper) putCachedSnapshotHash(tempName string, key snapshotResumeHashKey, sha string) {
	if tempName == "" || sha == "" {
		return
	}
	s.mu.Lock()
	if s.snapshotHashCache == nil {
		s.snapshotHashCache = make(map[string]cachedSnapshotHash)
	}
	s.snapshotHashCache[tempName] = cachedSnapshotHash{key: key, sha256: sha}
	s.mu.Unlock()
}

func (s *Shipper) deleteCachedSnapshotHash(tempName string) {
	if tempName == "" {
		return
	}
	s.mu.Lock()
	delete(s.snapshotHashCache, tempName)
	s.mu.Unlock()
}

func hashFileSHA256(f *os.File) (string, int64, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func (s *Shipper) produceSnapshot(ctx context.Context, srcPath, dstPath string) error {
	if s.cfg.SnapshotProducer != nil {
		return s.cfg.SnapshotProducer(ctx, srcPath, dstPath)
	}
	return VacuumSQLiteSnapshot(ctx, srcPath, dstPath)
}

func (s *Shipper) runExport(ctx context.Context, _ string, argv []string, dstPath string, maxBytes int64) error {
	if s.cfg.ExportRunner == nil {
		return ErrExportRunnerNotConfigured
	}
	return s.cfg.ExportRunner(ctx, argv, dstPath, maxBytes)
}

func isRefusedPath(artPath string, refused []RefusedPath) bool {
	for _, r := range refused {
		prefix := strings.Trim(r.NativeRelativePath, "/")
		if prefix == "" {
			continue
		}
		if artPath == prefix || strings.HasPrefix(artPath, prefix+"/") {
			return true
		}
	}
	return false
}

func inProgressTempBytes(st *State) int64 {
	if st == nil {
		return 0
	}
	var total int64
	for _, entry := range st.Artifacts {
		if entry != nil && entry.SnapshotInProgress != nil && entry.SnapshotInProgress.ArtifactSize > 0 {
			total += entry.SnapshotInProgress.ArtifactSize
		}
	}
	return total
}

func (s *Shipper) remainingRunCap(st *State) int64 {
	maxRun := s.cfg.MaxRunBytes
	if maxRun <= 0 {
		return DefaultMaxRoundBytes * 32 // 2 GiB fallback
	}
	var used int64
	if st != nil && st.RunBytesShippedRunID == s.cfg.RunID {
		used = st.RunBytesShipped
	}
	if used >= maxRun {
		return 0
	}
	return maxRun - used
}

func (s *Shipper) remainingTempCap(st *State) int64 {
	rem := s.remainingRunCap(st)
	inProg := inProgressTempBytes(st)
	if inProg >= rem {
		return 0
	}
	return rem - inProg
}

func (s *Shipper) recordRunBytesShipped(st *State, n int64) {
	if st == nil || n <= 0 {
		return
	}
	if st.RunBytesShippedRunID != s.cfg.RunID {
		st.RunBytesShippedRunID = s.cfg.RunID
		st.RunBytesShipped = 0
	}
	st.RunBytesShipped += n
}

func (s *Shipper) shipSnapshotArtifactLocked(
	ctx context.Context,
	resolvedHome string,
	st *State,
	art DiscoveredArtifact,
	effectiveMaxSeg int64,
	opts RoundOptions,
	remainingBudget *int64,
	res *RoundResult,
) (stopRound bool, fatalErr error) {
	entry, tracked := st.Artifacts[art.NativeRelativePath]
	if !tracked && matchesDeferredBaselinePrefix(art.NativeRelativePath, st.DeferredBaselinePrefixes) {
		now := s.now().UTC()
		entry = &ArtifactState{
			NativeRelativePath: art.NativeRelativePath,
			ArtifactKind:       art.Kind,
			Baseline:           true,
			NeedsBaseline:      true,
			OriginHubID:        st.OriginHubID,
			UpdatedAt:          &now,
		}
		st.Artifacts[art.NativeRelativePath] = entry
		tracked = true
		if err := SaveState(s.cfg.HomeDir, st); err != nil {
			return true, err
		}
	}

	srcFile, srcFI, err := openArtifactNoFollow(resolvedHome, art.NativeRelativePath)
	if err != nil {
		res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("open artifact: %w", err)
		return false, nil
	}
	fid, fidErr := fileIdentityFn(srcFI)
	_ = srcFile.Close()
	if fidErr != nil {
		res.ArtifactErrors[art.NativeRelativePath] = fidErr
		return false, nil
	}

	fp := sourceStatFingerprint{
		Size:    srcFI.Size(),
		MtimeNS: srcFI.ModTime().UnixNano(),
	}
	if art.Kind == ArtifactKindSnapshot {
		walSize, walMtime, hasWAL, werr := statSiblingWALNoFollow(resolvedHome, art.NativeRelativePath)
		if werr != nil {
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("stat wal sibling: %w", werr)
			return false, nil
		}
		fp.WALSize = walSize
		fp.WALMtimeNS = walMtime
		fp.HasWAL = hasWAL
	}

	now := s.now().UTC()
	if !tracked {
		entry = &ArtifactState{
			NativeRelativePath: art.NativeRelativePath,
			ArtifactKind:       art.Kind,
			Inode:              fid.Ino,
			Device:             fid.Dev,
			FileID:             fid.String(),
			Baseline:           false,
			OriginHubID:        st.OriginHubID,
			UpdatedAt:          &now,
		}
		startGenerationLocked(entry, 0, "", 0, "", false)
		setBaselineOnceLocked(entry, false, 0, "", 0)
		st.Artifacts[art.NativeRelativePath] = entry
	} else {
		if entry.NativeRelativePath == "" {
			entry.NativeRelativePath = art.NativeRelativePath
		}
		if entry.ArtifactKind == "" {
			entry.ArtifactKind = art.Kind
		}
		if entry.OriginHubID == "" {
			entry.OriginHubID = st.OriginHubID
		}
		entry.Inode = fid.Ino
		entry.Device = fid.Dev
		entry.FileID = fid.String()
	}

	// Clear a per-artifact rejection park when a new run_id starts.
	if entry.Rejected && s.cfg.RunID != "" && entry.RejectedRunID != "" && entry.RejectedRunID != s.cfg.RunID {
		entry.Rejected = false
		entry.RejectedReason = ""
		entry.RejectedRunID = ""
		entry.UpdatedAt = &now
		if err := SaveState(s.cfg.HomeDir, st); err != nil {
			return true, err
		}
	}

	// Complete deferred baseline on first successful open.
	if entry.NeedsBaseline {
		if !st.BackfillExisting && !s.cfg.BackfillExisting {
			fp.applyToEntry(entry)
			gapAt := now
			entry.SnapshotGap = SnapshotGapPreBaselineContent
			entry.SnapshotGapRecordedAt = &gapAt
		}
		startGenerationLocked(entry, 0, "", 0, GenReasonRebaseline, false)
		setBaselineOnceLocked(entry, true, 0, "", 0)
		entry.NeedsBaseline = false
		entry.LastError = ""
		entry.UpdatedAt = &now
		if err := SaveState(s.cfg.HomeDir, st); err != nil {
			return true, err
		}
	}

	if entry.Rejected {
		return false, nil
	}

	// S3a: a snapshot or export artifact that already existed at the run's
	// baseline holds pre-baseline content and must never be shipped. Record an
	// explicit gap (also backfilling upgraded pre-S3a baseline entries), log
	// once per run, and count it in RoundResult.GapArtifacts.
	if entry.SnapshotGap == "" && entry.Baseline && !st.BackfillExisting && !s.cfg.BackfillExisting {
		gapAt := now
		entry.SnapshotGap = SnapshotGapPreBaselineContent
		entry.SnapshotGapRecordedAt = &gapAt
		entry.UpdatedAt = &now
		if err := SaveState(s.cfg.HomeDir, st); err != nil {
			return true, err
		}
	}
	if entry.SnapshotGap != "" {
		res.GapArtifacts++
		gapDirty := false
		if entry.SnapshotInProgress != nil {
			s.deleteCachedSnapshotHash(entry.SnapshotInProgress.TempName)
			_ = removeTmpFileNoFollow(resolvedHome, entry.SnapshotInProgress.TempName)
			entry.SnapshotInProgress = nil
			entry.SnapshotAttemptedAt = nil
			entry.Pending = nil
			entry.UpdatedAt = &now
			gapDirty = true
		}
		if entry.SnapshotGapLoggedRunID != s.cfg.RunID {
			slog.Info("trajectory shipper: skipping artifact with capture gap",
				"artifact", art.NativeRelativePath,
				"artifact_kind", art.Kind,
				"gap", entry.SnapshotGap,
				"run_id", s.cfg.RunID,
			)
			entry.SnapshotGapLoggedRunID = s.cfg.RunID
			entry.UpdatedAt = &now
			gapDirty = true
		}
		if gapDirty {
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
		}
		return false, nil
	}

	// Step A: Resume an in-progress snapshot generation if its temp file is
	// still present and hash-verified (reusing the in-memory hash cache keyed
	// by temp-file dev/inode, size, and mtime to avoid re-hashing the whole
	// temp file every round); otherwise abandon the generation and take a
	// fresh snapshot below.
	var tmpFile *os.File
	if entry.SnapshotInProgress != nil {
		snap := entry.SnapshotInProgress
		f, fi, oerr := openTmpFileNoFollow(resolvedHome, snap.TempName)
		valid := false
		if oerr == nil {
			if fi.Size() == snap.ArtifactSize {
				cacheKey, cacheable := makeSnapshotHashKey(fi)
				if cacheable {
					if cachedSHA, hit := s.getCachedSnapshotHash(snap.TempName, cacheKey); hit && cachedSHA == snap.ArtifactSHA256 {
						valid = true
					}
				}
				if !valid {
					gotHash, _, herr := hashFileSHA256Fn(f)
					if herr == nil && gotHash == snap.ArtifactSHA256 {
						valid = true
						if cacheable {
							s.putCachedSnapshotHash(snap.TempName, cacheKey, gotHash)
						}
					}
				}
			}
			if !valid {
				_ = f.Close()
			}
		}
		if valid {
			tmpFile = f
		} else {
			s.deleteCachedSnapshotHash(snap.TempName)
			_ = removeTmpFileNoFollow(resolvedHome, snap.TempName)
			entry.SnapshotInProgress = nil
			entry.SnapshotAttemptedAt = nil
			startGenerationLocked(entry, 0, "", 0, GenReasonSnapshotAbandoned, true)
			res.GenerationBumps++
			entry.UpdatedAt = &now
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
		}
	}

	// Step B: If no in-progress snapshot is active, check change detection and
	// SnapshotMinInterval, then produce a new snapshot/export temp file.
	if entry.SnapshotInProgress == nil {
		hasBaselineOrCommit := entry.SnapshotSHA256 != "" ||
			(entry.Baseline && !st.BackfillExisting && !s.cfg.BackfillExisting) ||
			entry.SnapshotSourceSize > 0
		if hasBaselineOrCommit && fp.matchesEntry(entry) {
			return false, nil
		}

		ignoreInterval := opts.Final || opts.Reason == ReasonSessionEnd || opts.Reason == ReasonPreStop
		minInterval := art.SnapshotMinInterval
		if minInterval <= 0 {
			minInterval = DefaultSnapshotMinInterval
		}
		lastSnap := entry.SnapshotCommittedAt
		if entry.SnapshotAttemptedAt != nil && (lastSnap == nil || entry.SnapshotAttemptedAt.After(*lastSnap)) {
			lastSnap = entry.SnapshotAttemptedAt
		}
		if !ignoreInterval && lastSnap != nil && now.Sub(*lastSnap) < minInterval {
			return false, nil
		}

		// Skip starting a new snapshot/export subprocess when the remaining
		// round deadline is too short to complete safely (e.g. tail of pre_stop).
		if deadline, hasDeadline := ctx.Deadline(); hasDeadline && time.Until(deadline) < MinSnapshotProductionDeadline {
			return false, nil
		}

		remRunCap := s.remainingRunCap(st)
		if remRunCap <= 0 {
			res.Truncated = true
			return true, nil
		}
		// Bound aggregate temp disk use across all in-progress snapshots by the
		// remaining run cap. If existing in-progress temp files already occupy
		// the available headroom, skip producing a new snapshot so those
		// in-progress generations can resume and release their temp files.
		remTempCap := s.remainingTempCap(st)
		if remTempCap <= 0 {
			return false, nil
		}

		// If this artifact was previously recorded as too_large for this run,
		// do not retry until a new run starts, more cap headroom frees up, or
		// the source shrinks below the remaining cap. Compare against the
		// dedicated too_large fingerprint so the last committed snapshot's
		// fingerprint is never overwritten.
		if entry.SnapshotTooLarge {
			capFreed := remTempCap > entry.SnapshotTooLargeCap
			newRun := entry.SnapshotTooLargeRunID != s.cfg.RunID
			sourceShrank := art.Kind == ArtifactKindSnapshot && (fp.Size+fp.WALSize) <= remTempCap && !fp.matchesTooLargeEntry(entry)
			exportChanged := art.Kind == ArtifactKindExport && !fp.matchesTooLargeEntry(entry)
			if !capFreed && !newRun && !sourceShrank && !exportChanged {
				return false, nil
			}
			clearSnapshotTooLarge(entry)
		}

		// Pre-check source db + wal size before running VACUUM INTO so an
		// oversized database never writes a multi-megabyte temp file to disk.
		if art.Kind == ArtifactKindSnapshot && (fp.Size+fp.WALSize) > remTempCap {
			capErr := fmt.Errorf("%w: source size %d exceeds remaining temp/run cap %d", ErrSnapshotCapExceeded, fp.Size+fp.WALSize, remTempCap)
			attemptTime := now
			entry.SnapshotAttemptedAt = &attemptTime
			fp.applyTooLargeToEntry(entry, remTempCap, s.cfg.RunID)
			entry.LastError = capErr.Error()
			entry.UpdatedAt = &now
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
			res.ArtifactErrors[art.NativeRelativePath] = capErr
			return false, nil
		}

		tmpDir, err := ensureTmpDir(resolvedHome)
		if err != nil {
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("ensure snapshot tmp dir: %w", err)
			return false, nil
		}

		prefix, ext := "snap", ".db"
		snapshotMethod := SnapshotMethodVacuumInto
		if art.Kind == ArtifactKindSnapshot && len(art.AllowedTables) > 0 {
			snapshotMethod = SnapshotMethodAllowlistCopy
		} else if art.Kind == ArtifactKindExport {
			prefix, ext = "export", ".out"
			snapshotMethod = ""
		}
		tmpName, err := randomSnapshotTmpName(prefix, ext)
		if err != nil {
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("generate snapshot temp name: %w", err)
			return false, nil
		}
		dstPath := filepath.Join(tmpDir, tmpName)

		attemptTime := now
		entry.SnapshotAttemptedAt = &attemptTime

		var prodErr error
		if art.Kind == ArtifactKindExport {
			prodErr = s.runExport(ctx, resolvedHome, art.ExportCommand, dstPath, remTempCap)
		} else {
			srcAbs := filepath.Join(resolvedHome, filepath.FromSlash(art.NativeRelativePath))
			prodCtx := WithSnapshotMaxBytes(ctx, remTempCap)
			if len(art.AllowedTables) > 0 {
				prodCtx = WithSnapshotAllowedTables(prodCtx, art.AllowedTables)
			}
			if art.SchemaProfile != "" {
				prodCtx = WithSnapshotSchemaProfile(prodCtx, art.SchemaProfile)
			}
			prodErr = s.produceSnapshot(prodCtx, srcAbs, dstPath)
		}
		if prodErr != nil {
			_ = removeTmpFileNoFollow(resolvedHome, tmpName)
			if errors.Is(prodErr, context.Canceled) || (errors.Is(prodErr, context.DeadlineExceeded) && ctx.Err() != nil) {
				return true, prodErr
			}
			if errors.Is(prodErr, ErrSnapshotNoAllowlistedTables) {
				fp.applyToEntry(entry)
				entry.ConsecutiveFailures = 0
				entry.LastError = ""
				entry.UpdatedAt = &now
				if err := SaveState(s.cfg.HomeDir, st); err != nil {
					return true, err
				}
				return false, nil
			}
			if errors.Is(prodErr, ErrSnapshotSchemaMismatch) {
				res.SchemaMismatchSkipped++
				s.schemaMismatchSkipped.Add(1)
				slog.Warn("trajectory shipper: skipping sqlite snapshot due to schema mismatch",
					"artifact", art.NativeRelativePath,
					"harness", s.spec.Name,
					"reason", prodErr.Error(),
				)
				fp.applyToEntry(entry)
				entry.Rejected = true
				entry.RejectedReason = prodErr.Error()
				entry.RejectedRunID = s.cfg.RunID
				entry.ConsecutiveFailures = 0
				entry.LastError = prodErr.Error()
				entry.UpdatedAt = &now
				if err := SaveState(s.cfg.HomeDir, st); err != nil {
					return true, err
				}
				return false, nil
			}
			if errors.Is(prodErr, ErrSnapshotCapExceeded) {
				fp.applyTooLargeToEntry(entry, remTempCap, s.cfg.RunID)
			}
			entry.ConsecutiveFailures++
			entry.LastError = prodErr.Error()
			entry.UpdatedAt = &now
			_ = SaveState(s.cfg.HomeDir, st)
			res.ArtifactErrors[art.NativeRelativePath] = prodErr
			return false, nil
		}

		f, fi, oerr := openTmpFileNoFollow(resolvedHome, tmpName)
		if oerr != nil {
			_ = removeTmpFileNoFollow(resolvedHome, tmpName)
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("open produced snapshot: %w", oerr)
			return false, nil
		}
		tmpSize := fi.Size()
		if tmpSize <= 0 {
			_ = f.Close()
			_ = removeTmpFileNoFollow(resolvedHome, tmpName)
			res.ArtifactErrors[art.NativeRelativePath] = errors.New("produced snapshot is empty")
			return false, nil
		}
		if tmpSize > remTempCap {
			_ = f.Close()
			_ = removeTmpFileNoFollow(resolvedHome, tmpName)
			capErr := fmt.Errorf("%w: size %d exceeds remaining temp/run cap %d", ErrSnapshotCapExceeded, tmpSize, remTempCap)
			fp.applyTooLargeToEntry(entry, remTempCap, s.cfg.RunID)
			entry.LastError = capErr.Error()
			entry.UpdatedAt = &now
			_ = SaveState(s.cfg.HomeDir, st)
			res.ArtifactErrors[art.NativeRelativePath] = capErr
			return false, nil
		}

		tmpSHA256, hashedSize, herr := hashFileSHA256Fn(f)
		if herr != nil || hashedSize != tmpSize {
			_ = f.Close()
			_ = removeTmpFileNoFollow(resolvedHome, tmpName)
			if herr == nil {
				herr = errors.New("snapshot temp file changed while hashing")
			}
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("hash produced snapshot: %w", herr)
			return false, nil
		}

		// Hash dedupe: if the produced snapshot is byte-identical to the last
		// committed snapshot, discard the temp file and record the updated
		// source stat fingerprint without allocating a new generation.
		if entry.SnapshotSHA256 != "" && tmpSHA256 == entry.SnapshotSHA256 {
			_ = f.Close()
			_ = removeTmpFileNoFollow(resolvedHome, tmpName)
			fp.applyToEntry(entry)
			entry.ConsecutiveFailures = 0
			entry.LastError = ""
			entry.UpdatedAt = &now
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
			return false, nil
		}

		// Allocate the next generation (keeps gen 0 when the current generation
		// is provably empty; increments generation for each subsequent snapshot).
		if !generationIsProvablyEmpty(entry) {
			startGenerationLocked(entry, 0, "", 0, GenReasonSnapshot, true)
			res.GenerationBumps++
		} else {
			startGenerationLocked(entry, 0, "", 0, "", false)
		}
		entry.SnapshotInProgress = &InProgressSnapshot{
			TempName:       tmpName,
			ArtifactSize:   tmpSize,
			ArtifactSHA256: tmpSHA256,
			SnapshotMethod: snapshotMethod,
			SourceSize:     fp.Size,
			SourceMtimeNS:  fp.MtimeNS,
			WALSize:        fp.WALSize,
			WALMtimeNS:     fp.WALMtimeNS,
			HasWAL:         fp.HasWAL,
		}
		entry.UpdatedAt = &now
		if err := SaveState(s.cfg.HomeDir, st); err != nil {
			_ = f.Close()
			return true, err
		}
		if cacheKey, cacheable := makeSnapshotHashKey(fi); cacheable {
			s.putCachedSnapshotHash(tmpName, cacheKey, tmpSHA256)
		}
		tmpFile = f
	}
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
	}()

	// Step C: Validate the exact snapshot copy bytes through the shared
	// schema-validation choke point (covering both fresh Step B snapshots and
	// resumed/retried Step A snapshots), then ship chunked segments
	// [0, ArtifactSize) from tmpFile.
	snap := entry.SnapshotInProgress
	if art.Kind == ArtifactKindSnapshot {
		var schemaProfile string
		if rule, rerr := matchArtifactRule(art.NativeRelativePath, s.spec); rerr == nil {
			schemaProfile = rule.SchemaProfile
		}
		if schemaProfile == "" {
			schemaProfile = art.SchemaProfile
		}
		if schemaProfile != "" {
			if verr := validateSnapshotCopyBeforeShip(ctx, tmpFile, snap.ArtifactSize, snap.SnapshotMethod, schemaProfile); verr != nil {
				_ = tmpFile.Close()
				tmpFile = nil
				s.deleteCachedSnapshotHash(snap.TempName)
				_ = removeTmpFileNoFollow(resolvedHome, snap.TempName)
				entry.SnapshotInProgress = nil
				entry.Pending = nil
				if errors.Is(verr, context.Canceled) || (errors.Is(verr, context.DeadlineExceeded) && ctx.Err() != nil) {
					return true, verr
				}
				if errors.Is(verr, ErrSnapshotSchemaMismatch) {
					res.SchemaMismatchSkipped++
					s.schemaMismatchSkipped.Add(1)
					slog.Warn("trajectory shipper: skipping sqlite snapshot due to schema mismatch",
						"artifact", art.NativeRelativePath,
						"harness", s.spec.Name,
						"reason", verr.Error(),
					)
					fp.applyToEntry(entry)
					entry.Rejected = true
					entry.RejectedReason = verr.Error()
					entry.RejectedRunID = s.cfg.RunID
					entry.ConsecutiveFailures = 0
					entry.LastError = verr.Error()
					entry.UpdatedAt = &now
					if err := SaveState(s.cfg.HomeDir, st); err != nil {
						return true, err
					}
					return false, nil
				}
				entry.ConsecutiveFailures++
				entry.LastError = verr.Error()
				entry.UpdatedAt = &now
				_ = SaveState(s.cfg.HomeDir, st)
				res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("validate snapshot copy schema: %w", verr)
				return false, nil
			}
		}
	}
	for *remainingBudget > 0 && entry.RawCommittedOffset < snap.ArtifactSize {
		if err := ctx.Err(); err != nil {
			return true, err
		}

		var (
			raw         []byte
			byteEnd     int64
			ok          bool
			fromPending bool
		)

		if entry.Pending != nil {
			if entry.Pending.ByteEnd <= entry.RawCommittedOffset {
				entry.Pending = nil
			} else if entry.Pending.ByteEnd > snap.ArtifactSize {
				entry.Pending = nil
			} else {
				pendingLen := entry.Pending.ByteEnd - entry.RawCommittedOffset
				if pendingLen > *remainingBudget {
					res.BudgetExhausted = true
					return false, nil
				}
				buf := make([]byte, pendingLen)
				n, rerr := tmpFile.ReadAt(buf, entry.RawCommittedOffset)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("read pending snapshot chunk: %w", rerr)
					return false, nil
				}
				if int64(n) != pendingLen {
					res.ArtifactErrors[art.NativeRelativePath] = io.ErrUnexpectedEOF
					return false, nil
				}
				sum := sha256.Sum256(buf)
				if hex.EncodeToString(sum[:]) == entry.Pending.RawSHA256 {
					raw = buf
					byteEnd = entry.Pending.ByteEnd
					ok = true
					fromPending = true
				} else {
					entry.Pending = nil
				}
			}
		}

		if !fromPending {
			raw, byteEnd, ok, err = PlanFixedChunk(
				tmpFile,
				snap.ArtifactSize,
				entry.RawCommittedOffset,
				effectiveMaxSeg,
				*remainingBudget,
			)
			if err != nil {
				res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("plan snapshot chunk: %w", err)
				return false, nil
			}
			if !ok {
				if snap.ArtifactSize-entry.RawCommittedOffset > *remainingBudget {
					res.BudgetExhausted = true
				}
				return false, nil
			}
		}

		originHubID := entry.OriginHubID
		if originHubID == "" {
			originHubID = st.OriginHubID
		}
		artSize := snap.ArtifactSize
		seg, err := BuildSegment(SegmentMeta{
			Harness:            s.spec.Name,
			NativeRelativePath: art.NativeRelativePath,
			ArtifactKind:       art.Kind,
			Generation:         entry.Generation,
			ByteStart:          entry.RawCommittedOffset,
			IncompleteTail:     false,
			SessionID:          art.SessionID,
			OriginHubID:        originHubID,
			ArtifactSize:       &artSize,
			ArtifactSHA256:     snap.ArtifactSHA256,
			SnapshotMethod:     snap.SnapshotMethod,
		}, raw)
		if err != nil {
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("build snapshot segment: %w", err)
			return false, nil
		}

		if st.RefusedPendingRebaseline {
			if prober, isProber := s.cfg.Uploader.(Prober); isProber {
				probeRes, probeErr := prober.Probe(ctx, seg)
				*remainingBudget -= seg.RawSize
				switch probeRes.Outcome {
				case OutcomeCaptureUnavailable:
					res.CaptureUnavailable = true
					return true, nil
				case OutcomePolicyRefused:
					msg := probeRes.Message
					if msg == "" && probeErr != nil {
						msg = probeErr.Error()
					}
					if msg == "" {
						msg = "capture_policy_refused"
					}
					res.PolicyRefused = true
					res.PolicyRefusedReason = msg
					return true, nil
				case OutcomeRetryable, "":
					if probeErr != nil {
						res.ArtifactErrors[art.NativeRelativePath] = probeErr
					}
					return true, nil
				default:
					if _, rerr := s.rebaselineLocked(ctx, st, "capture_accepted", false); rerr != nil {
						return true, rerr
					}
					return true, nil
				}
			}
		}

		if !fromPending {
			now := s.now().UTC()
			entry.Pending = &PendingSegment{
				ByteEnd:        seg.ByteEnd,
				RawSHA256:      seg.RawSHA256,
				IncompleteTail: false,
			}
			entry.UpdatedAt = &now
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
		}

		shipRes, shipErr := s.cfg.Uploader.Ship(ctx, seg)
		now := s.now().UTC()
		*remainingBudget -= seg.RawSize

		switch shipRes.Outcome {
		case OutcomeCommitted:
			if shipErr != nil {
				entry.ConsecutiveFailures++
				entry.LastError = shipErr.Error()
				entry.UpdatedAt = &now
				if err := SaveState(s.cfg.HomeDir, st); err != nil {
					return true, err
				}
				res.ArtifactErrors[art.NativeRelativePath] = shipErr
				if *remainingBudget <= 0 {
					res.BudgetExhausted = true
				}
				return false, nil
			}
			if err := commitSegmentLocked(entry, seg.ByteStart, byteEnd, "", 0, now); err != nil {
				return true, err
			}
			s.recordRunBytesShipped(st, seg.RawSize)
			res.SegmentsShipped++
			res.BytesShipped += seg.RawSize

			if entry.RawCommittedOffset >= snap.ArtifactSize {
				entry.SnapshotSHA256 = snap.ArtifactSHA256
				entry.SnapshotSize = snap.ArtifactSize
				entry.SnapshotCommittedAt = &now
				entry.SnapshotSourceSize = snap.SourceSize
				entry.SnapshotSourceMtimeNS = snap.SourceMtimeNS
				entry.SnapshotWALSize = snap.WALSize
				entry.SnapshotWALMtimeNS = snap.WALMtimeNS
				entry.SnapshotHasWAL = snap.HasWAL
				tempToRemove := snap.TempName
				entry.SnapshotInProgress = nil
				if err := SaveState(s.cfg.HomeDir, st); err != nil {
					return true, err
				}
				_ = tmpFile.Close()
				tmpFile = nil
				s.deleteCachedSnapshotHash(tempToRemove)
				_ = removeTmpFileNoFollow(resolvedHome, tempToRemove)
				return false, nil
			}
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}

		case OutcomeConflict:
			msg := shipRes.Message
			if msg == "" && shipErr != nil {
				msg = shipErr.Error()
			}
			if msg == "" {
				msg = GenReasonConflict
			}
			tempToRemove := snap.TempName
			entry.SnapshotInProgress = nil
			startGenerationLocked(entry, 0, "", 0, GenReasonConflict, true)
			res.GenerationBumps++
			entry.ConsecutiveFailures++
			entry.LastError = msg
			entry.UpdatedAt = &now
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
			_ = tmpFile.Close()
			tmpFile = nil
			s.deleteCachedSnapshotHash(tempToRemove)
			_ = removeTmpFileNoFollow(resolvedHome, tempToRemove)
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("segment conflict: %s", msg)
			if *remainingBudget <= 0 {
				res.BudgetExhausted = true
			}
			return false, nil

		case OutcomeRejected:
			msg := shipRes.Message
			if msg == "" && shipErr != nil {
				msg = shipErr.Error()
			}
			if msg == "" {
				msg = "segment rejected"
			}
			tempToRemove := snap.TempName
			entry.Pending = nil
			entry.SnapshotInProgress = nil
			entry.Rejected = true
			entry.RejectedReason = msg
			entry.RejectedRunID = s.cfg.RunID
			entry.ConsecutiveFailures++
			entry.LastError = msg
			entry.UpdatedAt = &now
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
			_ = tmpFile.Close()
			tmpFile = nil
			s.deleteCachedSnapshotHash(tempToRemove)
			_ = removeTmpFileNoFollow(resolvedHome, tempToRemove)
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("segment rejected: %s", msg)
			return false, nil

		case OutcomeCaptureUnavailable:
			res.CaptureUnavailable = true
			st.RefusedPendingRebaseline = true
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
			return true, nil

		case OutcomePolicyRefused:
			msg := shipRes.Message
			if msg == "" && shipErr != nil {
				msg = shipErr.Error()
			}
			if msg == "" {
				msg = "capture_policy_refused"
			}
			res.PolicyRefused = true
			res.PolicyRefusedReason = msg
			st.RefusedPendingRebaseline = true
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
			return true, nil

		case OutcomeRunCapExceeded:
			msg := shipRes.Message
			if msg == "" && shipErr != nil {
				msg = shipErr.Error()
			}
			if msg == "" {
				msg = "run_cap_exceeded"
			}
			tempToRemove := snap.TempName
			entry.SnapshotInProgress = nil
			st.Truncated = true
			st.TruncatedRunID = s.cfg.RunID
			st.TruncatedReason = msg
			entry.Truncated = true
			entry.TruncatedRunID = s.cfg.RunID
			entry.UpdatedAt = &now
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
			_ = tmpFile.Close()
			tmpFile = nil
			s.deleteCachedSnapshotHash(tempToRemove)
			_ = removeTmpFileNoFollow(resolvedHome, tempToRemove)
			res.Truncated = true
			return true, nil

		default:
			errObj := shipErr
			if errObj == nil {
				if shipRes.Message != "" {
					errObj = errors.New(shipRes.Message)
				} else {
					errObj = errors.New("retryable upload failure")
				}
			}
			entry.ConsecutiveFailures++
			entry.LastError = errObj.Error()
			entry.UpdatedAt = &now
			if err := SaveState(s.cfg.HomeDir, st); err != nil {
				return true, err
			}
			res.ArtifactErrors[art.NativeRelativePath] = errObj
			if *remainingBudget <= 0 {
				res.BudgetExhausted = true
			}
			return false, nil
		}
	}

	if *remainingBudget <= 0 && entry.SnapshotInProgress != nil && entry.RawCommittedOffset < entry.SnapshotInProgress.ArtifactSize {
		res.BudgetExhausted = true
	}
	return false, nil
}
