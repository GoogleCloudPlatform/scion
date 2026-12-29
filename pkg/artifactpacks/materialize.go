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
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
)

// MaterializeSource re-verifies the pack digest and writes ONLY the contents
// of source/ into a new private sibling staging directory via *os.Root
// confined exclusive creation (fixed 0644 files), then publishes it to destDir
// with an exclusive no-replace directory rename. Temporary trees are removed
// on every failure exit.
func MaterializeSource(pack *ParsedPack, destDir string) error {
	if pack == nil {
		return errors.New("pack is nil")
	}
	if destDir == "" {
		return errors.New("destination directory is required")
	}
	// Re-verify canonical digest before writing any bytes.
	gotDigest := ComputeDigest(pack.CanonicalManifest, pack.Files)
	if gotDigest != pack.Digest {
		return fmt.Errorf("%w: digest mismatch before materialization (got %s, want %s)", ErrInvalidPack, gotDigest, pack.Digest)
	}

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return fmt.Errorf("resolve destination path: %w", err)
	}
	parentDir := filepath.Dir(absDest)
	if info, err := os.Stat(parentDir); err != nil {
		return fmt.Errorf("destination parent directory: %w", err)
	} else if !info.IsDir() {
		return fmt.Errorf("destination parent %q is not a directory", parentDir)
	}

	stagingDir, err := os.MkdirTemp(parentDir, ".scion-build-pack-staging-*")
	if err != nil {
		return fmt.Errorf("create staging directory: %w", err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	root, err := os.OpenRoot(stagingDir)
	if err != nil {
		return fmt.Errorf("open confined staging root: %w", err)
	}

	paths := make([]string, 0, len(pack.Files))
	for p := range pack.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, fullPath := range paths {
		if !strings.HasPrefix(fullPath, SourcePrefix) {
			_ = root.Close()
			return fmt.Errorf("%w: unexpected non-source path %q", ErrInvalidPack, fullPath)
		}
		rel := strings.TrimPrefix(fullPath, SourcePrefix)
		if err := ValidateRelativePath(fullPath); err != nil {
			_ = root.Close()
			return fmt.Errorf("%w: %v", ErrInvalidPack, err)
		}
		relDir := path.Dir(rel)
		if relDir != "." && relDir != "" {
			if err := mkdirAllInRoot(root, relDir); err != nil {
				_ = root.Close()
				return fmt.Errorf("create directory %q: %w", relDir, err)
			}
		}
		f, err := rootopen.OpenFileForWrite(root, rel, 0o644, false)
		if err != nil {
			_ = root.Close()
			return fmt.Errorf("create file %q: %w", rel, err)
		}
		data := pack.Files[fullPath]
		if len(data) > 0 {
			if _, err := f.Write(data); err != nil {
				_ = f.Close()
				_ = root.Close()
				return fmt.Errorf("write file %q: %w", rel, err)
			}
		}
		if err := f.Close(); err != nil {
			_ = root.Close()
			return fmt.Errorf("close file %q: %w", rel, err)
		}
	}
	if err := root.Close(); err != nil {
		return fmt.Errorf("close staging root: %w", err)
	}

	if err := publishDirExclusive(stagingDir, absDest); err != nil {
		return err
	}
	published = true
	return nil
}

func mkdirAllInRoot(root *os.Root, relDir string) error {
	segs := strings.Split(relDir, "/")
	cur := ""
	for _, seg := range segs {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if err := root.Mkdir(filepath.FromSlash(cur), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}
