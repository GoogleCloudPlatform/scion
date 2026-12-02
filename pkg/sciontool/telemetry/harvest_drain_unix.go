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

package telemetry

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/internal/pinnedfd"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

// outboxFchown is the fd-based chown used by pinned broker drain operations
// when running as root (test seam).
var outboxFchown = func(fd int, uid, gid int) error {
	return unix.Fchown(fd, uid, gid)
}

var (
	outboxPendingStatHookMu sync.RWMutex
	outboxPendingStatHook   func(ctx context.Context, name string) error
)

// SetOutboxPendingStatHookForTest installs a test hook invoked before each
// file stat/open during computePinnedPendingStats and returns a restore func.
func SetOutboxPendingStatHookForTest(fn func(ctx context.Context, name string) error) func() {
	outboxPendingStatHookMu.Lock()
	prev := outboxPendingStatHook
	outboxPendingStatHook = fn
	outboxPendingStatHookMu.Unlock()
	return func() {
		outboxPendingStatHookMu.Lock()
		outboxPendingStatHook = prev
		outboxPendingStatHookMu.Unlock()
	}
}

const (
	maxPinnedMetaBytes        = 64 << 10
	maxPinnedOutboxDirEntries = 4096
	pinnedLineReaderBufBytes  = 32 << 10
)

// Per-file and per-drain scan/read byte caps for hostile-home protection
// (variables only so unit tests can exercise tight caps without huge fixtures).
var (
	brokerMaxFileBytes  int64 = analyticsOutboxMaxPending
	brokerMaxDrainBytes int64 = analyticsOutboxMaxPending
)

func checkPinnedOutboxOwnerUID(label string, ownerUID, homeUID uint32) error {
	euid := outboxGeteuid()
	if euid == 0 {
		if ownerUID != 0 && ownerUID != homeUID {
			return fmt.Errorf("analytics outbox: %s owned by uid %d, want 0 or %d: %w",
				label, ownerUID, homeUID, privatefs.ErrNotPrivate)
		}
		return nil
	}
	if int(ownerUID) != euid {
		return fmt.Errorf("analytics outbox: %s owned by uid %d, want %d: %w",
			label, ownerUID, euid, privatefs.ErrNotPrivate)
	}
	return nil
}

// openPinnedOutboxDir walks homeDir -> .scion -> analytics-outbox-hub using
// O_DIRECTORY|O_NOFOLLOW and enforces the single-owner UID contract on each
// directory. Returns os.ErrNotExist when .scion or analytics-outbox-hub is
// absent without creating anything.
func openPinnedOutboxDir(homeDir string) (dirFD int, homeUID, homeGID uint32, err error) {
	homeFD, err := unix.Open(homeDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, 0, 0, fmt.Errorf("analytics outbox: open home dir: %w", err)
	}
	var homeStat unix.Stat_t
	if err := unix.Fstat(homeFD, &homeStat); err != nil {
		_ = unix.Close(homeFD)
		return -1, 0, 0, fmt.Errorf("analytics outbox: fstat home dir: %w", err)
	}
	homeUID, homeGID = homeStat.Uid, homeStat.Gid

	scionFD, err := openPinnedChildDir(homeFD, ".scion", homeUID)
	_ = unix.Close(homeFD)
	if err != nil {
		return -1, 0, 0, err
	}

	outboxFD, err := openPinnedChildDir(scionFD, hubAnalyticsOutboxName, homeUID)
	_ = unix.Close(scionFD)
	if err != nil {
		return -1, 0, 0, err
	}

	return outboxFD, homeUID, homeGID, nil
}

func openPinnedChildDir(parentFD int, name string, homeUID uint32) (int, error) {
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return -1, os.ErrNotExist
		}
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return -1, fmt.Errorf("analytics outbox: refusing %s: %w", name, privatefs.ErrReparsePoint)
		}
		return -1, fmt.Errorf("analytics outbox: openat %s: %w", name, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("analytics outbox: fstat %s: %w", name, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("analytics outbox: %s is not a directory", name)
	}
	if err := checkPinnedOutboxOwnerUID(name, st.Uid, homeUID); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func validatePinnedFileName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return errors.New("analytics outbox: invalid filename")
	}
	return nil
}

// openPinnedFileNoFollow opens an existing regular file strictly under dirFD
// without ever calling open() on a non-regular inode (device node, FIFO,
// socket, directory, or symlink), and verifies regular-file type, owner UID,
// and (when root) st_nlink == 1.
func openPinnedFileNoFollow(dirFD int, name string, flags int, homeUID uint32) (*os.File, unix.Stat_t, error) {
	if err := validatePinnedFileName(name); err != nil {
		return nil, unix.Stat_t{}, err
	}
	fd, st, err := pinnedfd.OpenRegularFD(dirFD, name, flags, "analytics outbox")
	if err != nil {
		return nil, unix.Stat_t{}, err
	}
	if err := checkPinnedOutboxOwnerUID("outbox file", st.Uid, homeUID); err != nil {
		_ = unix.Close(fd)
		return nil, unix.Stat_t{}, err
	}
	if outboxGeteuid() == 0 && st.Nlink > 1 {
		_ = unix.Close(fd)
		return nil, unix.Stat_t{}, fmt.Errorf("analytics outbox: refusing hard-linked file (nlink=%d): %w", st.Nlink, ErrOutboxHardLinkRefused)
	}
	return os.NewFile(uintptr(fd), name), st, nil
}

// verifyPinnedEntryIfPresent verifies that name, if present in dirFD, is a
// safe regular file (not a symlink, non-regular file, wrong owner, or hard
// link when running as root). Missing files return nil.
func verifyPinnedEntryIfPresent(dirFD int, name string, homeUID uint32) error {
	f, _, err := openPinnedFileNoFollow(dirFD, name, unix.O_RDONLY, homeUID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = f.Close()
	return nil
}

func readPinnedTrimmed(dirFD int, name string, homeUID uint32) (string, error) {
	f, _, err := openPinnedFileNoFollow(dirFD, name, unix.O_RDONLY, homeUID)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxPinnedMetaBytes))
	if err != nil {
		return "", fmt.Errorf("analytics outbox: read metadata file: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// readPinnedRelocatedMarker checks the "relocated" entry under dirFD:
//   - Absent (ENOENT): returns ("", nil).
//   - Parking directory (relocated/<hub>/ from P6.3a): verifies S_IFDIR and
//     owner UID without following symlinks and returns ("", nil); the broker
//     never descends into or drains parked relocation units.
//   - Symlink: refuses with privatefs.ErrReparsePoint.
//   - Legacy sticky marker regular file: reads and returns its trimmed content
//     so the caller reports HubMismatch.
func readPinnedRelocatedMarker(dirFD int, homeUID uint32) (string, error) {
	fd, err := unix.Openat(dirFD, "relocated", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		defer func() { _ = unix.Close(fd) }()
		var st unix.Stat_t
		if ferr := unix.Fstat(fd, &st); ferr != nil {
			return "", fmt.Errorf("analytics outbox: fstat relocated: %w", ferr)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return "", errors.New("analytics outbox: relocated is not a directory")
		}
		if oerr := checkPinnedOutboxOwnerUID("relocated", st.Uid, homeUID); oerr != nil {
			return "", oerr
		}
		return "", nil
	}
	if errors.Is(err, syscall.ENOENT) {
		return "", nil
	}
	if errors.Is(err, syscall.ELOOP) {
		return "", fmt.Errorf("analytics outbox: refusing symlink: %w", privatefs.ErrReparsePoint)
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return readPinnedTrimmed(dirFD, "relocated", homeUID)
	}
	return "", fmt.Errorf("analytics outbox: openat relocated: %w", err)
}

func readPinnedCursor(dirFD int, homeUID uint32) (int64, int64, error) {
	raw, err := readPinnedTrimmed(dirFD, "cursor", homeUID)
	if err != nil || raw == "" {
		return 0, 0, err
	}
	parts := strings.Fields(raw)
	if len(parts) != 2 {
		return 0, 0, errors.New("analytics outbox: corrupt cursor")
	}
	fileNum, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || fileNum < 0 {
		return 0, 0, errors.New("analytics outbox: corrupt cursor file number")
	}
	offset, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || offset < 0 {
		return 0, 0, errors.New("analytics outbox: corrupt cursor offset")
	}
	return fileNum, offset, nil
}

func writePinnedAtomic(dirFD int, name string, data []byte, owner *OutboxOwner, homeUID uint32) error {
	if err := validatePinnedFileName(name); err != nil {
		return err
	}
	// Explicitly refuse replacing an existing symlink, non-regular file, or
	// hard link as root so a planted target is reported as an error.
	if err := verifyPinnedEntryIfPresent(dirFD, name, homeUID); err != nil {
		return err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("analytics outbox: temp random: %w", err)
	}
	tmpName := "." + name + ".tmp-" + hex.EncodeToString(rnd[:])
	fd, err := unix.Openat(dirFD, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("analytics outbox: create temp %s: %w", tmpName, err)
	}
	cleanup := func() {
		_ = unix.Unlinkat(dirFD, tmpName, 0)
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		_ = unix.Close(fd)
		cleanup()
		return fmt.Errorf("analytics outbox: fchmod %s: %w", tmpName, err)
	}
	if outboxGeteuid() == 0 && owner != nil && owner.UID > 0 {
		if err := outboxFchown(fd, owner.UID, owner.GID); err != nil {
			_ = unix.Close(fd)
			cleanup()
			return fmt.Errorf("analytics outbox: fchown %s: %w", tmpName, err)
		}
	}
	f := os.NewFile(uintptr(fd), tmpName)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("analytics outbox: write %s: %w", tmpName, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("analytics outbox: sync %s: %w", tmpName, err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("analytics outbox: close %s: %w", tmpName, err)
	}
	if err := unix.Renameat(dirFD, tmpName, dirFD, name); err != nil {
		cleanup()
		return fmt.Errorf("analytics outbox: renameat %s: %w", name, err)
	}
	_ = unix.Fsync(dirFD)
	return nil
}

func lockPinnedOutbox(ctx context.Context, dirFD int, wait time.Duration, owner *OutboxOwner, homeUID uint32) (func(), error) {
	f, _, err := openPinnedFileNoFollow(dirFD, "lock", unix.O_RDWR, homeUID)
	if errors.Is(err, os.ErrNotExist) {
		fd, cerr := unix.Openat(dirFD, "lock", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_NOCTTY|unix.O_CLOEXEC, 0o600)
		if errors.Is(cerr, syscall.EEXIST) {
			f, _, err = openPinnedFileNoFollow(dirFD, "lock", unix.O_RDWR, homeUID)
			if err != nil {
				return nil, err
			}
		} else if cerr != nil {
			return nil, fmt.Errorf("analytics outbox: create lock: %w", cerr)
		} else {
			if err := unix.Fchmod(fd, 0o600); err != nil {
				_ = unix.Close(fd)
				_ = unix.Unlinkat(dirFD, "lock", 0)
				return nil, fmt.Errorf("analytics outbox: fchmod lock: %w", err)
			}
			if outboxGeteuid() == 0 && owner != nil && owner.UID > 0 {
				if err := outboxFchown(fd, owner.UID, owner.GID); err != nil {
					_ = unix.Close(fd)
					_ = unix.Unlinkat(dirFD, "lock", 0)
					return nil, fmt.Errorf("analytics outbox: fchown lock: %w", err)
				}
			}
			f = os.NewFile(uintptr(fd), "lock")
		}
	} else if err != nil {
		return nil, err
	}

	if wait <= 0 {
		wait = analyticsLockWait
	}
	deadline := time.Now().Add(wait)
	backoff := 2 * time.Millisecond
	const maxBackoff = 50 * time.Millisecond
	for {
		lerr := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if lerr == nil {
			break
		}
		if errors.Is(lerr, unix.EINTR) {
			continue
		}
		if !errors.Is(lerr, unix.EWOULDBLOCK) && !errors.Is(lerr, unix.EAGAIN) {
			_ = f.Close()
			return nil, fmt.Errorf("analytics outbox: locking: %w", lerr)
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			_ = f.Close()
			return nil, ErrAnalyticsOutboxLocked
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = f.Close()
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				return nil, ErrAnalyticsOutboxLocked
			}
			return nil, ctxErr
		}
		sleep := backoff
		if rem < sleep {
			sleep = rem
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ErrAnalyticsOutboxLocked
			}
			return nil, ctx.Err()
		case <-timer.C:
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}

	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}

func readPinnedDirNames(dirFD int) ([]string, error) {
	dupFD, err := unix.FcntlInt(uintptr(dirFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: dup dirfd: %w", err)
	}
	f := os.NewFile(uintptr(dupFD), "analytics-outbox-hub")
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("analytics outbox: rewind dirfd: %w", err)
	}
	entries, err := f.ReadDir(maxPinnedOutboxDirEntries + 1)
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: readdir: %w", err)
	}
	if len(entries) > maxPinnedOutboxDirEntries {
		return nil, fmt.Errorf("analytics outbox: directory has more than %d entries: %w", maxPinnedOutboxDirEntries, ErrOutboxTooLarge)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

type pinnedOutboxListing struct {
	ready      []int64
	finalizing []string
	hasStaging bool
}

func scanPinnedOutbox(dirFD int) (pinnedOutboxListing, error) {
	names, err := readPinnedDirNames(dirFD)
	if err != nil {
		return pinnedOutboxListing{}, err
	}
	var out pinnedOutboxListing
	for _, name := range names {
		switch {
		case name == "staging.jsonl":
			out.hasStaging = true
		case strings.HasPrefix(name, "finalizing-") && strings.HasSuffix(name, ".jsonl"):
			out.finalizing = append(out.finalizing, name)
		case strings.HasPrefix(name, "ready-") && strings.HasSuffix(name, ".jsonl"):
			raw := strings.TrimSuffix(strings.TrimPrefix(name, "ready-"), ".jsonl")
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
				out.ready = append(out.ready, n)
			}
		}
	}
	sort.Slice(out.ready, func(i, j int) bool { return out.ready[i] < out.ready[j] })
	sort.Strings(out.finalizing)
	return out, nil
}

func stampHubIDInMemory(line []byte, verifiedHubID string) ([]byte, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil || len(raw) == 0 {
		return nil, false
	}
	if existingRaw, ok := raw["hub_id"]; ok {
		var existing string
		if err := json.Unmarshal(existingRaw, &existing); err == nil && existing != "" {
			if existing != verifiedHubID {
				return nil, false
			}
			return line, true
		}
	}
	encoded, err := json.Marshal(verifiedHubID)
	if err != nil {
		return nil, false
	}
	raw["hub_id"] = encoded
	out, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	return out, true
}

// readBoundedOutboxLine reads one '\n'-terminated line from r using ReadSlice
// (fixed buffer, no unbounded allocation), enforcing maxLineBytes per line,
// *fileRem per file, *drainRem per drain, and ctx cancellation on every chunk.
func readBoundedOutboxLine(
	ctx context.Context,
	r *bufio.Reader,
	maxLineBytes int,
	fileRem *int64,
	drainRem *int64,
) (body []byte, consumed int64, oversized bool, eof bool, err error) {
	var buf []byte
	for {
		if err := ctx.Err(); err != nil {
			return nil, consumed, oversized, false, err
		}
		frag, rerr := r.ReadSlice('\n')
		if len(frag) > 0 {
			n := int64(len(frag))
			consumed += n
			*fileRem -= n
			*drainRem -= n
			if *fileRem < 0 || *drainRem < 0 {
				return nil, consumed, oversized, false, ErrOutboxTooLarge
			}
			if !oversized {
				payload := frag
				if rerr == nil && len(payload) > 0 && payload[len(payload)-1] == '\n' {
					payload = payload[:len(payload)-1]
				}
				if len(buf)+len(payload) > maxLineBytes {
					oversized = true
					buf = nil
				} else if len(payload) > 0 {
					buf = append(buf, payload...)
				}
			}
		}
		if rerr == nil {
			if oversized {
				return nil, consumed, true, false, nil
			}
			return buf, consumed, false, false, nil
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			return nil, consumed, oversized, true, nil
		}
		return nil, consumed, oversized, false, rerr
	}
}

func computePinnedPendingStats(ctx context.Context, dirFD int, homeUID uint32) (DrainStats, error) {
	if err := ctx.Err(); err != nil {
		return DrainStats{}, err
	}
	listing, err := scanPinnedOutbox(dirFD)
	if err != nil {
		return DrainStats{}, err
	}
	curFile, curOffset, err := readPinnedCursor(dirFD, homeUID)
	if err != nil {
		return DrainStats{}, err
	}

	var stats DrainStats
	drainRem := brokerMaxDrainBytes
	updateOldest := func(st unix.Stat_t) {
		mt := time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
		if !mt.IsZero() && (stats.OldestPending.IsZero() || mt.Before(stats.OldestPending)) {
			stats.OldestPending = mt
		}
	}
	countFile := func(name string, offset int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		outboxPendingStatHookMu.RLock()
		statHook := outboxPendingStatHook
		outboxPendingStatHookMu.RUnlock()
		if statHook != nil {
			if err := statHook(ctx, name); err != nil {
				return err
			}
		}
		f, st, err := openPinnedFileNoFollow(dirFD, name, unix.O_RDONLY, homeUID)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if st.Size <= offset {
			return nil
		}
		remBytes := st.Size - offset
		if remBytes > brokerMaxFileBytes {
			return fmt.Errorf("analytics outbox: file exceeds per-file limit: %w", ErrOutboxTooLarge)
		}
		if remBytes > drainRem {
			return fmt.Errorf("analytics outbox: pending files exceed per-drain limit: %w", ErrOutboxTooLarge)
		}
		stats.PendingBytes += remBytes
		updateOldest(st)
		if offset > 0 {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				return err
			}
		}
		r := bufio.NewReaderSize(f, pinnedLineReaderBufBytes)
		fileRem := brokerMaxFileBytes
		for {
			body, consumed, oversized, eof, rerr := readBoundedOutboxLine(ctx, r, analyticsMaxLineBytes, &fileRem, &drainRem)
			if rerr != nil {
				return rerr
			}
			if !eof && (len(body) > 0 || oversized) {
				stats.EventsPending++
			} else if eof && consumed > 0 && oversized {
				stats.EventsPending++
			}
			if eof {
				break
			}
		}
		return nil
	}

	if listing.hasStaging {
		if err := countFile("staging.jsonl", 0); err != nil {
			return stats, err
		}
	}
	for _, name := range listing.finalizing {
		if err := countFile(name, 0); err != nil {
			return stats, err
		}
	}
	for _, n := range listing.ready {
		if n < curFile {
			continue
		}
		var off int64
		if n == curFile {
			off = curOffset
		}
		if err := countFile(readyName(n), off); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

func drainOutboxOncePlatform(
	ctx context.Context,
	homeDir string,
	owner *OutboxOwner,
	post UsageIngestPostFunc,
	verifiedHubID string,
) (DrainStats, error) {
	if strings.TrimSpace(homeDir) == "" {
		if err := ctx.Err(); err != nil {
			return DrainStats{}, err
		}
		return DrainStats{NoOutbox: true}, nil
	}
	if post == nil {
		return DrainStats{}, errors.New("analytics outbox: post func is required")
	}

	// newAccountingCtx creates a short bounded context detached from attempt
	// cancellation, strictly capped at min(now+2s, callerAccountingDeadline)
	// when WithOutboxAccountingDeadline is present so post-deadline pending
	// accounting never extends past a caller fence (Pass 5 F1/R2).
	const outboxAccountingTimeout = 2 * time.Second
	newAccountingCtx := func() (context.Context, context.CancelFunc) {
		dl := time.Now().Add(outboxAccountingTimeout)
		if capDL, ok := ctx.Value(outboxAccountingDeadlineKey{}).(time.Time); ok && !capDL.IsZero() && capDL.Before(dl) {
			dl = capDL
		}
		return context.WithDeadline(context.WithoutCancel(ctx), dl)
	}

	dirFD, homeUID, homeGID, err := openPinnedOutboxDir(homeDir)
	if errors.Is(err, os.ErrNotExist) {
		return DrainStats{NoOutbox: true}, nil
	}
	if err != nil {
		return DrainStats{}, err
	}
	defer func() { _ = unix.Close(dirFD) }()

	if err := ctx.Err(); err != nil {
		// Attempt deadline already expired (e.g. consumed by trajectory phase):
		// do not post any batches, but compute bounded pending stats under a
		// short detached context so the report reflects pending usage events.
		acctCtx, cancel := newAccountingCtx()
		defer cancel()
		stats, _ := computePinnedPendingStats(acctCtx, dirFD, homeUID)
		return stats, err
	}

	if owner == nil {
		owner = &OutboxOwner{UID: int(homeUID), GID: int(homeGID)}
	}

	lockWait := analyticsLockWait
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return DrainStats{}, ctx.Err()
		}
		if remaining < lockWait {
			lockWait = remaining
		}
	}

	unlock, err := lockPinnedOutbox(ctx, dirFD, lockWait, owner, homeUID)
	if err != nil {
		return DrainStats{}, err
	}
	defer unlock()

	// Refuse symlinks, non-regular files, wrong owners, or root hard links on
	// every known control/dead-letter file before reading or mutating anything.
	for _, name := range []string{"hub_id", "cursor", "dead_letter.jsonl", "dead_letters", "epoch", "seq"} {
		if err := verifyPinnedEntryIfPresent(dirFD, name, homeUID); err != nil {
			return DrainStats{}, err
		}
	}

	relocated, err := readPinnedRelocatedMarker(dirFD, homeUID)
	if err != nil {
		return DrainStats{}, err
	}
	if relocated != "" {
		stats, serr := computePinnedPendingStats(ctx, dirFD, homeUID)
		if serr != nil {
			return stats, serr
		}
		stats.HubMismatch = true
		return stats, nil
	}

	pinned, err := readPinnedTrimmed(dirFD, "hub_id", homeUID)
	if err != nil {
		return DrainStats{}, err
	}
	if pinned != "" && verifiedHubID != "" && pinned != verifiedHubID {
		stats, serr := computePinnedPendingStats(ctx, dirFD, homeUID)
		if serr != nil {
			return stats, serr
		}
		stats.HubMismatch = true
		return stats, nil
	}

	initialStats, err := computePinnedPendingStats(ctx, dirFD, homeUID)
	if err != nil {
		return DrainStats{}, err
	}
	if initialStats.PendingBytes == 0 && initialStats.EventsPending == 0 {
		return DrainStats{}, nil
	}

	if verifiedHubID == "" || pinned != verifiedHubID {
		return initialStats, ErrAnalyticsHubNotVerified
	}

	// Build a HubUsageSink backed by the pinned ledger metadata (no path-based
	// outbox handle is ever touched).
	sink := &HubUsageSink{
		cfg: HubUsageSinkConfig{
			Post:  post,
			HubID: verifiedHubID,
		},
		now: time.Now,
	}
	maxEvents := sink.cfg.maxBatchEvents()
	maxBytes := sink.EffectiveMaxBatchBytes()
	if maxEvents <= 0 {
		maxEvents = telemetrycontract.UsageIngestMaxBatchEvents
	}
	if maxBytes <= 0 {
		maxBytes = telemetrycontract.UsageIngestMaxBatchBytes
	}

	listing, err := scanPinnedOutbox(dirFD)
	if err != nil {
		return initialStats, err
	}
	curFile, curOffset, err := readPinnedCursor(dirFD, homeUID)
	if err != nil {
		return initialStats, err
	}

	drained := 0
	dropped := 0
	drainRem := brokerMaxDrainBytes
	var drainErr error

	// drainPinnedFile streams complete lines from name (starting at startOffset),
	// enforcing analyticsMaxLineBytes per line, brokerMaxFileBytes per file, and
	// drainRem cumulatively across the drain. For ready files (readyFileNum >= 0),
	// cursor is advanced atomically after each acknowledged batch. On full EOF
	// without transient error, the file is unlinked via Unlinkat.
	drainPinnedFile := func(name string, readyFileNum int64, startOffset int64, stampHub bool) error {
		f, st, err := openPinnedFileNoFollow(dirFD, name, unix.O_RDONLY, homeUID)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()

		if st.Size > startOffset && st.Size-startOffset > brokerMaxFileBytes {
			return fmt.Errorf("analytics outbox: file exceeds per-file limit: %w", ErrOutboxTooLarge)
		}

		if startOffset > 0 {
			if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
				return fmt.Errorf("analytics outbox: seek file: %w", err)
			}
		}

		r := bufio.NewReaderSize(f, pinnedLineReaderBufBytes)
		fileRem := brokerMaxFileBytes
		offset := startOffset
		var batch [][]byte
		batchBytes := 0

		flushBatch := func() error {
			if len(batch) == 0 {
				return nil
			}
			outcome, serr := sink.SendBatch(ctx, batch)
			if serr != nil {
				if !IsPermanentSendError(serr) {
					return serr
				}
				// Permanent batch rejection: skip without writing to host dead_letter.jsonl,
				// but record the dropped count so the harvest report surfaces data loss.
				dropped += len(batch)
			} else {
				rejected := len(outcome.RejectedIndices)
				if rejected > 0 {
					dropped += rejected
				}
				if accepted := len(batch) - rejected; accepted > 0 {
					drained += accepted
				}
			}
			if readyFileNum >= 0 {
				cursorData := []byte(fmt.Sprintf("%d %d\n", readyFileNum, offset))
				if cerr := writePinnedAtomic(dirFD, "cursor", cursorData, owner, homeUID); cerr != nil {
					return cerr
				}
			}
			batch = batch[:0]
			batchBytes = 0
			return nil
		}

		for {
			body, consumed, oversized, eof, rerr := readBoundedOutboxLine(ctx, r, analyticsMaxLineBytes, &fileRem, &drainRem)
			if rerr != nil {
				if errors.Is(rerr, context.Canceled) || errors.Is(rerr, context.DeadlineExceeded) || errors.Is(rerr, ErrOutboxTooLarge) {
					return rerr
				}
				return fmt.Errorf("analytics outbox: read file: %w", rerr)
			}
			if eof {
				if consumed > 0 {
					// Trailing torn fragment (or oversized line) without '\n' cannot
					// be delivered and will be removed on unlink: count as dropped (O4).
					dropped++
				}
				break
			}
			offset += consumed
			if oversized {
				// Over-long line (> analyticsMaxLineBytes): treat as corrupt, skip and count.
				dropped++
				continue
			}
			if len(body) == 0 {
				continue
			}
			if stampHub {
				stamped, ok := stampHubIDInMemory(body, verifiedHubID)
				if !ok {
					// Unparseable or foreign-hub line: never follow or append to dead_letter.jsonl.
					dropped++
					continue
				}
				body = stamped
			}
			entryBytes := len(body)
			if len(batch) > 0 {
				entryBytes++
			}
			if len(batch) > 0 && (len(batch) >= maxEvents || batchBytes+entryBytes > maxBytes) {
				if err := flushBatch(); err != nil {
					return err
				}
				entryBytes = len(body)
			}
			batch = append(batch, body)
			batchBytes += entryBytes
			if len(batch) >= maxEvents {
				if err := flushBatch(); err != nil {
					return err
				}
			}
		}

		if err := flushBatch(); err != nil {
			return err
		}

		if err := unix.Unlinkat(dirFD, name, 0); err != nil && !errors.Is(err, syscall.ENOENT) {
			return fmt.Errorf("analytics outbox: unlinkat file: %w", err)
		}
		if readyFileNum >= 0 {
			cursorData := []byte(fmt.Sprintf("%d 0\n", readyFileNum+1))
			if cerr := writePinnedAtomic(dirFD, "cursor", cursorData, owner, homeUID); cerr != nil {
				return cerr
			}
		}
		_ = unix.Fsync(dirFD)
		return nil
	}

	// 1. Drain ready-*.jsonl files in numeric order.
	for _, n := range listing.ready {
		if n < curFile {
			// Verify before unlinking so a planted symlink is refused.
			if verr := verifyPinnedEntryIfPresent(dirFD, readyName(n), homeUID); verr != nil {
				drainErr = verr
				break
			}
			_ = unix.Unlinkat(dirFD, readyName(n), 0)
			continue
		}
		var off int64
		if n == curFile {
			off = curOffset
		}
		if err := drainPinnedFile(readyName(n), n, off, false); err != nil {
			drainErr = err
			break
		}
	}

	// 2. Drain finalizing-*.jsonl files in lexical order.
	if drainErr == nil {
		for _, name := range listing.finalizing {
			if err := drainPinnedFile(name, -1, 0, true); err != nil {
				drainErr = err
				break
			}
		}
	}

	// 3. Drain crash-left staging.jsonl.
	if drainErr == nil && listing.hasStaging {
		if err := drainPinnedFile("staging.jsonl", -1, 0, true); err != nil {
			drainErr = err
		}
	}

	var stats DrainStats
	var statErr error
	if !errors.Is(drainErr, ErrOutboxTooLarge) {
		acctCtx, cancel := newAccountingCtx()
		stats, statErr = computePinnedPendingStats(acctCtx, dirFD, homeUID)
		cancel()
	}
	stats.EventsDrained = drained
	stats.EventsDropped = dropped
	return stats, errors.Join(drainErr, statErr)
}
