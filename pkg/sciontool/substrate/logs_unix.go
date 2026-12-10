//go:build unix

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

package substrate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
)

// readLogFileTail safely reads a bounded tail (at most maxBytes bytes, and at
// most lines lines when lines > 0) from path without ever following a symlink
// at any path component, blocking on a FIFO, or reading a hardlinked or
// non-regular file.
//
// Because substrate-serve runs as UID 0 over a home directory owned by the
// unprivileged scion workload, every ancestor component is opened via
// dirfd.OpenParentNoFollow (O_DIRECTORY|O_NOFOLLOW), the leaf is opened with
// O_RDONLY|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC relative to that parent fd, and
// fstat on the open descriptor enforces S_IFREG and Nlink == 1 before any seek
// or read. When the file is larger than maxBytes, readLogFileTail seeks to
// st.Size - maxBytes - 1 in O(1) time (so even a huge sparse file allocates at
// most maxBytes+1 bytes) and trims any partial leading line.
func readLogFileTail(path string, maxBytes int64, lines int) (string, bool, error) {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
		return "", false, fmt.Errorf("%w: path must be a non-root absolute file path", errLogFileRefused)
	}
	if maxBytes <= 0 {
		return "", false, fmt.Errorf("%w: maxBytes must be positive", errLogFileRefused)
	}

	dirFd, leaf, err := dirfd.OpenParentNoFollow(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, os.ErrNotExist
		}
		if isRefusedLogOpenErr(err) {
			return "", false, fmt.Errorf("%w: %w", errLogFileRefused, err)
		}
		return "", false, err
	}
	defer func() { _ = dirfd.Close(dirFd) }()

	if leaf == "" || leaf == "." || leaf == ".." {
		return "", false, fmt.Errorf("%w: invalid log filename", errLogFileRefused)
	}

	f, err := dirfd.OpenAt(dirFd, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, os.ErrNotExist
		}
		if isRefusedLogOpenErr(err) {
			return "", false, fmt.Errorf("%w: %w", errLogFileRefused, err)
		}
		return "", false, err
	}
	defer func() { _ = f.Close() }()

	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return "", false, fmt.Errorf("fstat agent log: %w", err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
		return "", false, fmt.Errorf("%w: not a single-link regular file", errLogFileRefused)
	}

	if st.Size > maxBytes {
		offset := st.Size - maxBytes
		// Seek one byte before the tail window so trimTailAfterSeek can check
		// whether the window begins right after a newline (clean line boundary)
		// or in the middle of a line.
		if _, err := f.Seek(offset-1, io.SeekStart); err != nil {
			return "", false, fmt.Errorf("seek agent log: %w", err)
		}
		buf, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return "", false, fmt.Errorf("read agent log: %w", err)
		}
		tail, startedOnLineBoundary := trimTailAfterSeek(buf)
		content, truncated := applyLineTail(tail, lines, true, startedOnLineBoundary, false)
		return content, truncated, nil
	}

	buf, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", false, fmt.Errorf("read agent log: %w", err)
	}
	truncatedAtEnd := false
	if int64(len(buf)) > maxBytes {
		buf = trimTrailingIncompleteUTF8(buf[:maxBytes])
		truncatedAtEnd = true
	}
	content, truncated := applyLineTail(buf, lines, false, true, truncatedAtEnd)
	return content, truncated, nil
}

// isRefusedLogOpenErr reports whether an open/openat error indicates a symlink
// or non-regular / non-directory filesystem entry that must be refused.
func isRefusedLogOpenErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, syscall.EMLINK) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EISDIR) ||
		errors.Is(err, syscall.ENXIO) ||
		errors.Is(err, syscall.EOPNOTSUPP)
}
