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
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const lockPollInterval = 25 * time.Millisecond

// acquireDeliverLock acquires an exclusive advisory flock on path, respecting
// ctx cancellation. The returned unlock function releases the lock and closes
// the file descriptor.
//
// When running as root (e.g. `sciontool init`'s Conduit deliver-message route)
// with a non-zero ownerUID, opening an existing lock file avoids O_CREAT so
// Linux fs.protected_regular>=1 does not block root from locking a file
// created by the harness user in sticky /tmp. When creating a new lock file as
// root, it immediately fchowns it to ownerUID:ownerGID so subsequent exec-path
// `sciontool deliver` calls (running as the harness user) can open it O_RDWR.
//
// This deliberately deviates from pkg/util/filelock: DeliverVerified only runs
// inside Unix agent containers (never on Windows hosts, where flock_other.go
// fails closed) and requires context-cancellable non-blocking polling plus
// O_NOFOLLOW protection against symlink races in /tmp.
func acquireDeliverLock(ctx context.Context, path string, ownerUID, ownerGID int, sleep func(context.Context, time.Duration) bool) (func(), error) {
	if path == "" {
		return func() {}, nil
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
		if !sleep(ctx, lockPollInterval) {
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
	// File does not exist yet: create exclusively with O_NOFOLLOW.
	f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			// Raced with another process creating the lock file.
			return os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
		}
		return nil, err
	}
	_ = f.Chmod(0o644)
	if ownerUID > 0 && os.Geteuid() == 0 {
		if cerr := f.Chown(ownerUID, ownerGID); cerr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("chown deliver lock to %d:%d: %w", ownerUID, ownerGID, cerr)
		}
	}
	return f, nil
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
