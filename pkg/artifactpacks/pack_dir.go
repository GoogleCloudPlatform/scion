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

package artifactpacks

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// PackDirectory reads an unpacked build-pack directory (containing
// scion-build-pack.json and source/...), validates it, and returns its
// canonical .scion-build-pack.tgz bytes and ParsedPack.
func PackDirectory(dir string) ([]byte, *ParsedPack, error) {
	files := make(map[string][]byte)
	var fileCount int

	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			return &ValidationError{Issues: []ValidationIssue{{
				Path: relSlash, Code: "unsupported_entry_type", Message: "symlinks are not allowed in build packs",
			}}}
		}
		if d.IsDir() {
			if err := ValidateRelativePath(relSlash); err != nil {
				return &ValidationError{Issues: []ValidationIssue{{
					Path: relSlash, Code: "invalid_path", Message: err.Error(),
				}}}
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return &ValidationError{Issues: []ValidationIssue{{
				Path: relSlash, Code: "unsupported_entry_type", Message: "only regular files are allowed in build packs",
			}}}
		}
		if err := ValidateRelativePath(relSlash); err != nil {
			return &ValidationError{Issues: []ValidationIssue{{
				Path: relSlash, Code: "invalid_path", Message: err.Error(),
			}}}
		}
		fileCount++
		if fileCount > MaxFiles {
			return &ValidationError{Issues: []ValidationIssue{{
				Path: relSlash, Code: "too_many_files",
				Message: fmt.Sprintf("pack exceeds maximum of %d files", MaxFiles),
			}}}
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > MaxFileBytes {
			return fmt.Errorf("%w: file %q exceeds %d bytes", ErrTooLarge, relSlash, MaxFileBytes)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[relSlash] = data
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	parsed, err := ValidatePackFiles(files)
	if err != nil {
		return nil, nil, err
	}
	archive, err := ExportArchive(parsed)
	if err != nil {
		return nil, nil, err
	}
	return archive, parsed, nil
}
