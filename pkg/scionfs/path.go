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

package scionfs

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
)

// splitRel validates a relative path below a confined Dir and returns its
// path components. If allowDot is true and rel is ".", it returns nil, nil.
// Otherwise empty paths, ".", "..", absolute paths, NUL bytes, backslashes,
// and any component rejected by pathcanon.ValidName return ErrEscape.
func splitRel(rel string, allowDot bool) ([]string, error) {
	if rel == "" {
		return nil, fmt.Errorf("%w: empty relative path", ErrEscape)
	}
	if strings.ContainsRune(rel, 0) {
		return nil, fmt.Errorf("%w: NUL byte in path", ErrEscape)
	}
	if rel == "." {
		if allowDot {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: cannot target confined root %q", ErrEscape, rel)
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("%w: absolute path %q", ErrEscape, rel)
	}
	// Reject Windows drive-letter forms (e.g. "C:foo") on all platforms.
	if len(rel) >= 2 && rel[1] == ':' && ((rel[0] >= 'a' && rel[0] <= 'z') || (rel[0] >= 'A' && rel[0] <= 'Z')) {
		return nil, fmt.Errorf("%w: volume-prefixed path %q", ErrEscape, rel)
	}
	if strings.ContainsRune(rel, '\\') {
		return nil, fmt.Errorf("%w: backslash in relative path %q", ErrEscape, rel)
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("%w: invalid path component %q in %q", ErrEscape, part, rel)
		}
		if err := pathcanon.ValidName(part); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrEscape, err)
		}
	}
	return parts, nil
}

func joinDisplayPath(base string, parts ...string) string {
	elems := make([]string, 0, 1+len(parts))
	elems = append(elems, base)
	elems = append(elems, parts...)
	return filepath.Join(elems...)
}
