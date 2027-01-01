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

//go:build linux

package guestwatch

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func captureUnixSupported() bool { return true }

// dialCaptureUnix validates the capture socket path, ancestors, directory mode,
// and socket mode, dials the local Unix stream socket, verifies SO_PEERCRED
// UID and PID, and checks live child state — all outside registry locks.
// Every error returned is a fixed safe sentinel with no raw paths, PIDs, or UIDs.
func dialCaptureUnix(ctx context.Context, ep CaptureEndpoint, beforePeerCheck func()) (io.ReadWriteCloser, error) {
	if err := validateCaptureSocketPath(ep.SocketPath, ep.PeerUID); err != nil {
		return nil, err
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", ep.SocketPath)
	if err != nil {
		return nil, ErrCaptureUnavailable
	}
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, ErrCaptureUnavailable
	}

	if beforePeerCheck != nil {
		beforePeerCheck()
	}

	if err := verifyUnixPeerCred(unixConn, ep.PeerUID, ep.PeerPID); err != nil {
		_ = unixConn.Close()
		return nil, err
	}

	if ep.ProcessAlive != nil && !ep.ProcessAlive() {
		_ = unixConn.Close()
		return nil, ErrCaptureRetired
	}

	return unixConn, nil
}

// validateCaptureSocketPath enforces strict path, symlink, ancestor, directory,
// and socket permission checks on Linux.
func validateCaptureSocketPath(socketPath string, expectedUID uint32) error {
	if socketPath == "" || strings.ContainsRune(socketPath, 0) {
		return ErrCaptureUnavailable
	}
	if !filepath.IsAbs(socketPath) {
		return ErrCaptureUnavailable
	}
	// Reject non-canonical paths (e.g. containing "..", ".", or trailing slashes)
	// and abstract Unix socket names.
	if filepath.Clean(socketPath) != socketPath {
		return ErrCaptureUnavailable
	}

	genDir := filepath.Dir(socketPath)
	if genDir == "/" || genDir == "." {
		return ErrCaptureUnavailable
	}

	euid := uint32(os.Geteuid())

	// Walk every ancestor directory from "/" down to the parent of genDir.
	// Reject symlinks, non-directories, group/world-writable directories
	// (including sticky 01777 dirs like /tmp), and unowned directories.
	if err := validateAncestors(genDir, euid, expectedUID); err != nil {
		return err
	}

	// Validate the generation directory itself: real directory (no symlink),
	// exact 0700 permissions, owned by expectedUID or current euid.
	dirInfo, err := os.Lstat(genDir)
	if err != nil {
		return ErrCaptureUnavailable
	}
	dirMode := dirInfo.Mode()
	if dirMode&os.ModeSymlink != 0 || !dirMode.IsDir() {
		return ErrCaptureUnavailable
	}
	if dirMode.Perm() != 0o700 {
		return ErrCaptureUnavailable
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || (dirStat.Uid != expectedUID && dirStat.Uid != euid) {
		return ErrCaptureUnavailable
	}

	// Validate the socket itself: real Unix socket (no symlink), permissions
	// strictly owner-only 0600 or 0700, owned by expectedUID or current euid.
	sockInfo, err := os.Lstat(socketPath)
	if err != nil {
		return ErrCaptureUnavailable
	}
	sockMode := sockInfo.Mode()
	if sockMode&os.ModeSymlink != 0 || sockMode&os.ModeSocket == 0 {
		return ErrCaptureUnavailable
	}
	sockPerm := sockMode.Perm()
	if sockPerm != 0o600 && sockPerm != 0o700 {
		return ErrCaptureUnavailable
	}
	sockStat, ok := sockInfo.Sys().(*syscall.Stat_t)
	if !ok || (sockStat.Uid != expectedUID && sockStat.Uid != euid) {
		return ErrCaptureUnavailable
	}

	return nil
}

func validateAncestors(genDir string, euid, expectedUID uint32) error {
	// Split genDir (e.g. "/home/scion/.gw/g1") into ancestors above genDir:
	// "/", "/home", "/home/scion", "/home/scion/.gw".
	parent := filepath.Dir(genDir)
	parts := strings.Split(strings.TrimPrefix(parent, "/"), "/")

	cur := "/"
	if err := checkAncestorDir(cur, euid, expectedUID); err != nil {
		return err
	}
	if parent == "/" {
		return nil
	}
	for _, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		if err := checkAncestorDir(cur, euid, expectedUID); err != nil {
			return err
		}
	}
	return nil
}

func checkAncestorDir(dir string, euid, expectedUID uint32) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return ErrCaptureUnavailable
	}
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 || !mode.IsDir() {
		return ErrCaptureUnavailable
	}
	// Reject group-writable or world-writable ancestors.
	if mode.Perm()&0o022 != 0 {
		return ErrCaptureUnavailable
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ErrCaptureUnavailable
	}
	if st.Uid != 0 && st.Uid != euid && st.Uid != expectedUID {
		return ErrCaptureUnavailable
	}
	return nil
}

func verifyUnixPeerCred(conn *net.UnixConn, expectedUID uint32, expectedPID int) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return ErrCapturePeerMismatch
	}
	var (
		cred    *unix.Ucred
		sockErr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return ErrCapturePeerMismatch
	}
	if sockErr != nil || cred == nil {
		return ErrCapturePeerMismatch
	}
	if cred.Pid <= 0 || int(cred.Pid) != expectedPID || cred.Uid != expectedUID {
		return ErrCapturePeerMismatch
	}
	return nil
}
