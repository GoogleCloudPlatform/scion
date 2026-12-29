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

package artifactpacks

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func publishDirExclusive(stagingDir, destDir string) error {
	err := unix.Renameat2(unix.AT_FDCWD, stagingDir, unix.AT_FDCWD, destDir, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, unix.EEXIST), errors.Is(err, unix.ENOTEMPTY):
		return fmt.Errorf("destination %q already exists: %w", destDir, os.ErrExist)
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP):
		return fmt.Errorf("exclusive directory publication on this filesystem: %w", errors.ErrUnsupported)
	default:
		return fmt.Errorf("publish destination %q: %w", destDir, err)
	}
}
