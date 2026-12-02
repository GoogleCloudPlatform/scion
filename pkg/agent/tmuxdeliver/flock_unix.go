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

package tmuxdeliver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const lockPollInterval = 25 * time.Millisecond

// acquireDeliverLock acquires an exclusive advisory flock on path, respecting
// both ctx cancellation and an optional absolute deadline. The returned unlock
// function releases the lock and closes the file descriptor.
//
// When running as root (e.g. `sciontool init`'s Conduit deliver-message route)
// with a non-zero ownerUID, opening an existing lock file avoids O_CREAT so
// Linux fs.protected_regular>=1 does not block root from locking a file
// created by the harness user in sticky /tmp. When creating a new lock file as
// root, it creates a temp file, fchowns it to ownerUID:ownerGID, and atomically
// hard-links it to path so a concurrent harness-user caller never observes a
// root-owned lock file (closing the EACCES window) and an existing locked inode
// is never replaced.
//
// This deliberately deviates from pkg/util/filelock: DeliverVerified only runs
// inside Unix agent containers (on non-Unix hosts, flock_other.go provides an
// in-process per-path semaphore for unit tests) and requires context-cancellable
// non-blocking polling plus O_NOFOLLOW protection against symlink races in /tmp.
func acquireDeliverLock(ctx context.Context, path string, ownerUID, ownerGID int, deadline time.Time, now func() time.Time, sleep func(context.Context, time.Duration) bool) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	if now == nil {
		now = time.Now
	}
	f, err := openDeliverLockFile(path, ownerUID, ownerGID)
	if err != nil {
		return nil, fmt.Errorf("open deliver lock %s: %w", path, err)
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("stat deliver lock %s: %w", path, err)
		}
		return nil, fmt.Errorf("deliver lock %s is not a regular file", path)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, fmt.Errorf("flock %s: %w", path, err)
		}
		wait := lockPollInterval
		if !deadline.IsZero() {
			rem := deadline.Sub(now())
			if rem <= 0 {
				_ = f.Close()
				return nil, context.DeadlineExceeded
			}
			wait = min(wait, rem)
		}
		if !sleep(ctx, wait) {
			_ = f.Close()
			return nil, ctx.Err()
		}
	}
}

func openDeliverLockFile(path string, ownerUID, ownerGID int) (*os.File, error) {
	// Try opening an existing file without O_CREAT first so root can open a
	// harness-user-owned lock in sticky /tmp even under fs.protected_regular=2.
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// When running as root with a target harness UID, stage the new lock file
	// in a temp entry, fchown it before linking it at path, and link atomically
	// so no concurrent harness-user caller ever sees a root-owned path and no
	// existing locked inode is ever replaced.
	if ownerUID > 0 && os.Geteuid() == 0 {
		return createChownedLockFile(path, ownerUID, ownerGID)
	}
	// Unprivileged (or no target UID): create exclusively with O_NOFOLLOW.
	f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			// Raced with another process creating the lock file.
			return os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
		}
		return nil, err
	}
	_ = f.Chmod(0o644)
	return f, nil
}

func createChownedLockFile(path string, ownerUID, ownerGID int) (*os.File, error) {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	tmp := filepath.Join(dir, "."+base+".tmp-"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Chown(ownerUID, ownerGID); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("chown deliver lock to %d:%d: %w", ownerUID, ownerGID, err)
	}
	if err := os.Link(tmp, path); err != nil {
		_ = f.Close()
		if errors.Is(err, os.ErrExist) {
			return os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
		}
		return nil, err
	}
	return f, nil
}

// ReadRegularFileBounded opens path without following symlinks and without
// blocking on a FIFO (O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC), verifies via fstat on
// the opened descriptor that it is a regular file within maxBytes, and reads
// through io.LimitReader. Safe for root reads of harness-writable paths.
func ReadRegularFileBounded(path string, maxBytes int64) (string, bool) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", false
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxBytes {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(b)) > maxBytes {
		return "", false
	}
	return string(b), true
}

// writeFileNoFollow atomically writes data to path without following a symlink
// at path and, when running as root with ownerUID > 0, chowns the file to the
// harness user before renaming it into place.
func writeFileNoFollow(path string, data []byte, perm os.FileMode, ownerUID, ownerGID int) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+base+".tmp-"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if ownerUID > 0 && os.Geteuid() == 0 {
		if err := f.Chown(ownerUID, ownerGID); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
