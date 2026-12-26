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

package desktop

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func ownedByCurrentUser(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// checkPrivateDir requires path to be a real (non-symlink) directory owned by
// the current user with no group or other permission bits.
func checkPrivateDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("is a symlink")
	}
	if !fi.IsDir() {
		return errors.New("is not a directory")
	}
	if !ownedByCurrentUser(fi) {
		return errors.New("is not owned by the broker user")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("has mode %04o; want 0700", fi.Mode().Perm())
	}
	return nil
}

// ensurePrivateDir creates path (0700) when absent and then verifies it.
func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	return checkPrivateDir(path)
}

// checkOwnedSocket requires path to be a Unix socket (not a symlink) owned by
// the current user.
func checkOwnedSocket(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("is a symlink")
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return errors.New("is not a socket")
	}
	if !ownedByCurrentUser(fi) {
		return errors.New("is not owned by the broker user")
	}
	return nil
}

// readPrivateFile reads a regular, user-owned, 0600-or-stricter file of at
// most max bytes without following a final symlink.
func readPrivateFile(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("is not a regular file")
	}
	if !ownedByCurrentUser(fi) {
		return nil, errors.New("is not owned by the broker user")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("has mode %04o; want 0600", fi.Mode().Perm())
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("is too large")
	}
	return b, nil
}

// markerExists reports whether the named marker exists in dir. A marker that
// is anything but a regular file counts as present (fail closed).
func markerExists(dir, name string) (bool, error) {
	if err := checkPrivateDir(dir); err != nil {
		return false, err
	}
	_, err := os.Lstat(filepath.Join(dir, name))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// writeMarker durably creates the named 0600 marker in dir.
func writeMarker(dir, name string, body []byte) error {
	if err := checkPrivateDir(dir); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
