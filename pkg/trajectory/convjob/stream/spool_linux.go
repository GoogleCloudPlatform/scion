//go:build linux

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

package stream

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// OpenUnlinkedSpoolFile creates an anonymous temporary file inside dir using
// Linux O_TMPFILE|O_RDWR|O_CLOEXEC so no directory entry ever exists (eliminating
// any CreateTemp+Remove race window against an inotify-watching subprocess).
//
// If the underlying filesystem does not support O_TMPFILE (EOPNOTSUPP, EISDIR,
// or EINVAL — for example overlayfs /tmp), it falls back to CreateTemp followed
// by immediate os.Remove. On filesystems without O_TMPFILE, in-place tampering
// during the brief create+unlink window is detected by parent-held size+SHA-256
// verification on read-back (failing closed with ErrSpoolIntegrity and
// publishing nothing) rather than prevented by path absence.
func OpenUnlinkedSpoolFile(dir, pattern string) (*os.File, string, error) {
	f, namedPath, _, err := OpenUnlinkedSpoolFileWithMode(dir, pattern)
	return f, namedPath, err
}

// OpenUnlinkedSpoolFileWithMode behaves like OpenUnlinkedSpoolFile and also
// reports the active spool mode (SpoolModeOTmpfile or SpoolModeCreateUnlink).
func OpenUnlinkedSpoolFileWithMode(dir, pattern string) (*os.File, string, string, error) {
	fd, err := unix.Open(dir, unix.O_TMPFILE|unix.O_RDWR|unix.O_CLOEXEC, 0o600)
	if err == nil {
		return os.NewFile(uintptr(fd), filepath.Join(dir, "(o_tmpfile)")), "", SpoolModeOTmpfile, nil
	}
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EINVAL) {
		return nil, "", "", fmt.Errorf("open O_TMPFILE in %s: %w", dir, err)
	}
	// Fallback for filesystems without O_TMPFILE support (e.g. overlayfs /tmp):
	// create and immediately unlink; parent-held size+SHA-256 verification
	// detects any in-place tamper on read-back and fails closed.
	f, cErr := os.CreateTemp(dir, pattern)
	if cErr != nil {
		return nil, "", "", cErr
	}
	name := f.Name()
	if rErr := os.Remove(name); rErr != nil {
		_ = f.Close()
		return nil, "", "", fmt.Errorf("unlink spool file %s: %w", name, rErr)
	}
	return f, "", SpoolModeCreateUnlink, nil
}

// maxUnlinkedStepFDsForProcess returns how many per-session O_TMPFILE step
// descriptors this process may hold open concurrently, derived from the
// current RLIMIT_NOFILE soft limit (leaving headroom for other descriptors)
// and capped at DefaultMaxSessionsPerRun. Sessions beyond this budget spill
// into a single shared O_TMPFILE overflow spool so no named step file is ever
// created on Linux.
func maxUnlinkedStepFDsForProcess() int {
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &lim); err != nil {
		return 64
	}
	const headroom = 256
	if lim.Cur <= headroom+64 {
		return 64
	}
	avail := lim.Cur - headroom
	if avail > uint64(DefaultMaxSessionsPerRun) {
		return DefaultMaxSessionsPerRun
	}
	return int(avail)
}
