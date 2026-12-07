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

package appbinding

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ErrInvalidLocalSource indicates that a local application source path is
// malformed, not absolute, missing, a symlink, or not a directory.
var ErrInvalidLocalSource = errors.New("invalid local application source path")

// IsLocalSourceRef reports whether raw looks like a local filesystem path or
// file:// URI rather than a remote SCM/HTTP/rclone URI.
func IsLocalSourceRef(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "file://") {
		return true
	}
	if filepath.IsAbs(s) {
		return true
	}
	return false
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
	}
	return false
}

// ResolveLocalSourceDir validates and normalizes a workstation-local
// application directory path (either an absolute path or a file:// URI).
//
// It rejects empty paths, control characters, relative paths, non-local
// file:// hosts, symlinked root directories, and non-directories. Reading
// inside the returned directory must still go through projectbundle.ReadSourceDir
// (which confines traversal via *os.Root and rejects symlinks, hardlinks,
// devices, sockets, FIFOs, and path escapes).
func ResolveLocalSourceDir(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: path is empty", ErrInvalidLocalSource)
	}
	if hasControlChars(s) {
		return "", fmt.Errorf("%w: path must not contain control characters", ErrInvalidLocalSource)
	}

	dir := s
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", fmt.Errorf("%w: malformed URI: %v", ErrInvalidLocalSource, err)
		}
		if !strings.EqualFold(u.Scheme, "file") {
			return "", fmt.Errorf("%w: unsupported URI scheme %q (expected absolute path or file://)", ErrInvalidLocalSource, u.Scheme)
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", fmt.Errorf("%w: file:// URI must not specify remote host %q", ErrInvalidLocalSource, u.Host)
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("%w: file:// URI must not contain query or fragment", ErrInvalidLocalSource)
		}
		dir = filepath.FromSlash(u.Path)
		if hasControlChars(dir) {
			return "", fmt.Errorf("%w: decoded URI path must not contain control characters", ErrInvalidLocalSource)
		}
	}

	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%w: local application source path must be absolute", ErrInvalidLocalSource)
	}
	cleaned := filepath.Clean(dir)

	info, err := os.Lstat(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: directory does not exist", ErrInvalidLocalSource)
		}
		return "", fmt.Errorf("%w: cannot stat directory: %v", ErrInvalidLocalSource, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: local application source directory must not be a symlink", ErrInvalidLocalSource)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: path is not a directory", ErrInvalidLocalSource)
	}
	return cleaned, nil
}
