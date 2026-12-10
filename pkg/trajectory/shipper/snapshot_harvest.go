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
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"
)

const rawCopyCopyChunkBytes = 32 * 1024

// rawCopyTarSize returns the exact uncompressed POSIX USTAR tar byte length
// for a "db" member of dbSize bytes and an optional "wal" member of walSize
// bytes.
func rawCopyTarSize(dbSize, walSize int64, hasWAL bool) int64 {
	pad := func(n int64) int64 {
		if rem := n % 512; rem != 0 {
			return n + (512 - rem)
		}
		return n
	}
	total := int64(512) + pad(dbSize) + 1024 // db header + padded db + EOF trailer
	if hasWAL {
		total += 512 + pad(walSize)
	}
	return total
}

func copyExactContext(ctx context.Context, dst io.Writer, src io.Reader, expected int64) error {
	buf := make([]byte, rawCopyCopyChunkBytes)
	var remaining = expected
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		toRead := len(buf)
		if int64(toRead) > remaining {
			toRead = int(remaining)
		}
		n, rerr := src.Read(buf[:toRead])
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
			remaining -= int64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && remaining == 0 {
				break
			}
			if errors.Is(rerr, io.EOF) {
				return fmt.Errorf("source file truncated while reading raw copy (%d bytes short): %w", remaining, io.ErrUnexpectedEOF)
			}
			return rerr
		}
	}
	return nil
}

// buildRawCopyTar streams dbFile (and optional walFile) into a deterministic
// uncompressed POSIX USTAR tar in a broker-private temp file outside the agent
// home. Members are named "db" and (when hasWAL is true) "wal", with mode
// 0600, uid/gid 0, and mtime 0.
func buildRawCopyTar(
	ctx context.Context,
	dbFile *os.File,
	dbSize int64,
	walFile *os.File,
	walSize int64,
	hasWAL bool,
) (tarFile *os.File, tarPath string, tarSize int64, tarSHA256 string, err error) {
	tmp, err := os.CreateTemp("", "scion-harvest-rawcopy-*.tar")
	if err != nil {
		return nil, "", 0, "", fmt.Errorf("create raw-copy tar temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(tmp, h)}
	tw := tar.NewWriter(cw)

	writeMember := func(name string, f *os.File, size int64) error {
		if _, serr := f.Seek(0, io.SeekStart); serr != nil {
			return fmt.Errorf("seek %s: %w", name, serr)
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     size,
			Mode:     0o600,
			Uid:      0,
			Gid:      0,
			Uname:    "",
			Gname:    "",
			ModTime:  time.Unix(0, 0).UTC(),
			Format:   tar.FormatUSTAR,
		}
		if werr := tw.WriteHeader(hdr); werr != nil {
			return fmt.Errorf("write tar header %s: %w", name, werr)
		}
		if cerr := copyExactContext(ctx, tw, io.LimitReader(f, size), size); cerr != nil {
			return fmt.Errorf("copy tar member %s: %w", name, cerr)
		}
		return nil
	}

	if err := writeMember("db", dbFile, dbSize); err != nil {
		cleanup()
		return nil, "", 0, "", err
	}
	if hasWAL {
		if err := writeMember("wal", walFile, walSize); err != nil {
			cleanup()
			return nil, "", 0, "", err
		}
	}
	if err := tw.Close(); err != nil {
		cleanup()
		return nil, "", 0, "", fmt.Errorf("close raw-copy tar: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, "", 0, "", fmt.Errorf("rewind raw-copy tar: %w", err)
	}

	return tmp, tmpPath, cw.n, hex.EncodeToString(h.Sum(nil)), nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// shipHarvestSnapshotLocked ships a broker raw-copy snapshot (snapshot_method=
// "raw_copy_tar") for a single tracked, non-gapped, non-in-progress SQLite
// snapshot artifact in HarvestMode.
func (s *Shipper) shipHarvestSnapshotLocked(
	ctx context.Context,
	resolvedHome string,
	st *State,
	art DiscoveredArtifact,
	effectiveMaxSeg int64,
	roundMaxBytes int64,
	remainingBudget *int64,
	res *RoundResult,
) (stopRound bool, fatalErr error) {
	entry, tracked := st.Artifacts[art.NativeRelativePath]
	if !tracked || entry == nil || entry.NeedsBaseline || entry.SnapshotGap != "" || entry.SnapshotInProgress != nil {
		return false, nil
	}
	// Defense in depth: table-filtered SQLite snapshot rules must never be
	// raw-copied by the host broker (even if a caller constructed a
	// DiscoveredArtifact directly without discoverTrackedForHarvestLocked).
	if len(art.AllowedTables) > 0 {
		return false, nil
	}
	rule, err := matchArtifactRule(art.NativeRelativePath, s.spec)
	if err != nil || len(rule.AllowedTables) > 0 {
		return false, nil
	}
	schemaProfile := rule.SchemaProfile
	if schemaProfile == "" {
		schemaProfile = art.SchemaProfile
	}
	// Defense in depth: pre-baseline snapshots normally arrive with
	// SnapshotGap or NeedsBaseline set; keep this guard so a baseline entry
	// can never slip through if BackfillExisting is false.
	if entry.Baseline && !st.BackfillExisting && !s.cfg.BackfillExisting {
		return false, nil
	}
	if entry.ArtifactKind == "" {
		entry.ArtifactKind = art.Kind
	}
	if entry.OriginHubID == "" {
		entry.OriginHubID = st.OriginHubID
	}

	now := s.now().UTC()
	clearedRejection := false
	if entry.Rejected {
		if s.cfg.RunID == "" || entry.RejectedRunID == "" || entry.RejectedRunID == s.cfg.RunID {
			return false, nil
		}
		if schemaProfile == "" {
			entry.Rejected = false
			entry.RejectedReason = ""
			entry.RejectedRunID = ""
			entry.UpdatedAt = &now
			if err := s.saveState(st); err != nil {
				return true, err
			}
		} else {
			// For schema-profiled snapshots, keep entry.Rejected persisted on
			// disk until the raw copy passes schema validation.
			clearedRejection = true
		}
	}

	remRunCap := s.remainingRunCap(st)
	if remRunCap <= 0 {
		res.Truncated = true
		return true, nil
	}

	// Open the SQLite DB file via pinned no-follow regular-file open.
	dbFile, dbInfo, oerr := openArtifactNoFollow(resolvedHome, art.NativeRelativePath)
	if oerr != nil {
		if errors.Is(oerr, os.ErrNotExist) {
			return false, nil
		}
		res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("open snapshot source: %w", oerr)
		return false, nil
	}
	defer func() { _ = dbFile.Close() }()

	// Open the optional sibling -wal file via the same pinned no-follow check.
	// Any error other than ErrNotExist (symlink, hardlink, FIFO, wrong owner)
	// refuses the entire snapshot.
	var (
		walFile    *os.File
		walSize    int64
		walMtimeNS int64
		hasWAL     bool
	)
	wf, winfo, werr := openArtifactNoFollow(resolvedHome, art.NativeRelativePath+"-wal")
	if werr != nil {
		if !errors.Is(werr, os.ErrNotExist) {
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("open snapshot wal: %w", werr)
			return false, nil
		}
	} else {
		walFile = wf
		defer func() { _ = walFile.Close() }()
		walSize = winfo.Size()
		walMtimeNS = winfo.ModTime().UnixNano()
		hasWAL = true
	}

	fp := sourceStatFingerprint{
		Size:       dbInfo.Size(),
		MtimeNS:    dbInfo.ModTime().UnixNano(),
		WALSize:    walSize,
		WALMtimeNS: walMtimeNS,
		HasWAL:     hasWAL,
	}

	// Skip when the db+wal stat fingerprint has not changed since the last
	// committed snapshot.
	if entry.SnapshotSHA256 != "" && fp.matchesEntry(entry) {
		return false, nil
	}

	expectedTarSize := rawCopyTarSize(fp.Size, fp.WALSize, fp.HasWAL)

	// Respect previous too_large park for this run unless cap headroom freed up
	// or the source shrank.
	if entry.SnapshotTooLarge {
		capFreed := remRunCap > entry.SnapshotTooLargeCap
		newRun := entry.SnapshotTooLargeRunID != s.cfg.RunID
		sourceShrank := expectedTarSize <= remRunCap && !fp.matchesTooLargeEntry(entry)
		if !capFreed && !newRun && !sourceShrank {
			return false, nil
		}
		clearSnapshotTooLarge(entry)
	}

	// Enforce run cap before building the tar.
	if expectedTarSize > remRunCap {
		capErr := fmt.Errorf("%w: raw-copy tar size %d exceeds remaining run cap %d", ErrSnapshotCapExceeded, expectedTarSize, remRunCap)
		attemptTime := now
		entry.SnapshotAttemptedAt = &attemptTime
		fp.applyTooLargeToEntry(entry, remRunCap, s.cfg.RunID)
		entry.LastError = capErr.Error()
		entry.UpdatedAt = &now
		if err := s.saveState(st); err != nil {
			return true, err
		}
		res.ArtifactErrors[art.NativeRelativePath] = capErr
		return false, nil
	}

	// Enforce round cap: if earlier artifacts consumed budget in this round,
	// signal BudgetExhausted so the caller's next round gets a fresh budget.
	// If the tar exceeds the entire round cap, report cap exceeded without
	// setting BudgetExhausted so the harvest loop does not spin.
	if expectedTarSize > *remainingBudget {
		if *remainingBudget < roundMaxBytes && expectedTarSize <= roundMaxBytes {
			res.BudgetExhausted = true
			return false, nil
		}
		capErr := fmt.Errorf("%w: raw-copy tar size %d exceeds round cap %d", ErrSnapshotCapExceeded, expectedTarSize, roundMaxBytes)
		res.ArtifactErrors[art.NativeRelativePath] = capErr
		return false, nil
	}

	tarFile, tarPath, tarSize, tarSHA256, err := buildRawCopyTar(ctx, dbFile, fp.Size, walFile, fp.WALSize, fp.HasWAL)
	if err != nil {
		if errors.Is(err, context.Canceled) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil) {
			return true, err
		}
		res.ArtifactErrors[art.NativeRelativePath] = err
		return false, nil
	}
	defer func() {
		_ = tarFile.Close()
		_ = os.Remove(tarPath)
	}()

	if schemaProfile != "" {
		if verr := validateSnapshotCopyBeforeShip(ctx, tarFile, tarSize, SnapshotMethodRawCopyTar, schemaProfile); verr != nil {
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
				if err := s.saveState(st); err != nil {
					return true, err
				}
				return false, nil
			}
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("validate raw-copy snapshot schema: %w", verr)
			return false, nil
		}
	}

	if clearedRejection {
		entry.Rejected = false
		entry.RejectedReason = ""
		entry.RejectedRunID = ""
		entry.UpdatedAt = &now
		if err := s.saveState(st); err != nil {
			return true, err
		}
	}

	// Hash dedupe: if the tar is byte-identical to the last committed snapshot,
	// update the fingerprint without allocating a new generation.
	if entry.SnapshotSHA256 != "" && tarSHA256 == entry.SnapshotSHA256 {
		fp.applyToEntry(entry)
		entry.ConsecutiveFailures = 0
		entry.LastError = ""
		entry.UpdatedAt = &now
		if err := s.saveState(st); err != nil {
			return true, err
		}
		return false, nil
	}

	// Allocate the next generation (keep gen 0 when provably empty; increment
	// otherwise). Do not set SnapshotInProgress so in-container temp state is
	// never touched or left dangling.
	if !generationIsProvablyEmpty(entry) {
		startGenerationLocked(entry, 0, "", 0, GenReasonSnapshot, true)
		res.GenerationBumps++
	} else {
		startGenerationLocked(entry, 0, "", 0, "", false)
	}
	entry.UpdatedAt = &now
	if err := s.saveState(st); err != nil {
		return true, err
	}

	originHubID := entry.OriginHubID
	if originHubID == "" {
		originHubID = st.OriginHubID
	}

	for *remainingBudget > 0 && entry.RawCommittedOffset < tarSize {
		if err := ctx.Err(); err != nil {
			return true, err
		}

		raw, byteEnd, ok, err := PlanFixedChunk(
			tarFile,
			tarSize,
			entry.RawCommittedOffset,
			effectiveMaxSeg,
			*remainingBudget,
		)
		if err != nil {
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("plan raw-copy snapshot chunk: %w", err)
			return false, nil
		}
		if !ok {
			if tarSize-entry.RawCommittedOffset > *remainingBudget {
				res.BudgetExhausted = true
			}
			return false, nil
		}

		artSize := tarSize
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
			ArtifactSHA256:     tarSHA256,
			SnapshotMethod:     SnapshotMethodRawCopyTar,
		}, raw)
		if err != nil {
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("build raw-copy snapshot segment: %w", err)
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
					// Hub is accepting again; clear RefusedPendingRebaseline without
					// rebaselining in HarvestMode.
					st.RefusedPendingRebaseline = false
					if err := s.saveState(st); err != nil {
						return true, err
					}
				}
			}
		}

		now = s.now().UTC()
		entry.Pending = &PendingSegment{
			ByteEnd:        seg.ByteEnd,
			RawSHA256:      seg.RawSHA256,
			IncompleteTail: false,
		}
		entry.UpdatedAt = &now
		if err := s.saveState(st); err != nil {
			return true, err
		}

		shipRes, shipErr := s.cfg.Uploader.Ship(ctx, seg)
		now = s.now().UTC()
		*remainingBudget -= seg.RawSize

		switch shipRes.Outcome {
		case OutcomeCommitted:
			if shipErr != nil {
				entry.ConsecutiveFailures++
				entry.LastError = shipErr.Error()
				entry.UpdatedAt = &now
				if err := s.saveState(st); err != nil {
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

			if entry.RawCommittedOffset >= tarSize {
				entry.SnapshotSHA256 = tarSHA256
				entry.SnapshotSize = tarSize
				entry.SnapshotCommittedAt = &now
				fp.applyToEntry(entry)
				if err := s.saveState(st); err != nil {
					return true, err
				}
				return false, nil
			}
			if err := s.saveState(st); err != nil {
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
			startGenerationLocked(entry, 0, "", 0, GenReasonConflict, true)
			res.GenerationBumps++
			entry.ConsecutiveFailures++
			entry.LastError = msg
			entry.UpdatedAt = &now
			if err := s.saveState(st); err != nil {
				return true, err
			}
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
			entry.Pending = nil
			entry.Rejected = true
			entry.RejectedReason = msg
			entry.RejectedRunID = s.cfg.RunID
			entry.ConsecutiveFailures++
			entry.LastError = msg
			entry.UpdatedAt = &now
			if err := s.saveState(st); err != nil {
				return true, err
			}
			res.ArtifactErrors[art.NativeRelativePath] = fmt.Errorf("segment rejected: %s", msg)
			return false, nil

		case OutcomeCaptureUnavailable:
			res.CaptureUnavailable = true
			st.RefusedPendingRebaseline = true
			if err := s.saveState(st); err != nil {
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
			if err := s.saveState(st); err != nil {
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
			st.Truncated = true
			st.TruncatedRunID = s.cfg.RunID
			st.TruncatedReason = msg
			entry.Truncated = true
			entry.TruncatedRunID = s.cfg.RunID
			entry.UpdatedAt = &now
			if err := s.saveState(st); err != nil {
				return true, err
			}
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
			if err := s.saveState(st); err != nil {
				return true, err
			}
			res.ArtifactErrors[art.NativeRelativePath] = errObj
			if *remainingBudget <= 0 {
				res.BudgetExhausted = true
			}
			return false, nil
		}
	}

	return false, nil
}
