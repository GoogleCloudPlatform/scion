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

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// openCreateScionDir opens dirPath as a confined *scionfs.Dir, creating any
// missing trailing components below the deepest existing ancestor without
// following symbolic links at or below that ancestor.
func openCreateScionDir(dirPath string, perm fs.FileMode, opts scionfs.Options) (*scionfs.Dir, error) {
	clean := filepath.Clean(dirPath)
	if d, err := scionfs.Open(clean, opts); err == nil {
		return d, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	var missing []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			return nil, fmt.Errorf("cannot locate existing ancestor for %s", dirPath)
		}
		missing = append([]string{base}, missing...)
		cur = parent
		info, err := os.Lstat(cur)
		if err == nil {
			if scionfs.IsSymlinkOrReparse(info.Mode()) {
				return nil, fmt.Errorf("%w: %s", scionfs.ErrSymlink, cur)
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("%w: %s", scionfs.ErrNotDirectory, cur)
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return scionfs.OpenCreate(cur, path.Join(missing...), perm, opts)
}
