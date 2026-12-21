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

package stagedsecrets

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
)

func isOwnedByCurrentUID(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}

func verifyHostEnvSecretsDirForRemoval(clean string, requireTmpfs bool) bool {
	d, err := dirfd.OpenDirNoFollow(clean)
	if err != nil {
		return false
	}
	fi, statErr := d.Stat()
	_ = d.Close()
	if statErr != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return false
	}
	if !isOwnedByCurrentUID(fi) {
		return false
	}
	if requireTmpfs && checkRootTmpfsFn(clean) != nil {
		return false
	}
	return true
}

func writeEnvSecretsFileBytes(dir string, data []byte) (err error) {
	d, err := openEnvSecretsDir(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()

	path := filepath.Join(dir, EnvSecretsFile)
	fd := int(d.Fd())
	f, err := dirfd.CreateExclAt(fd, EnvSecretsFile, 0o600)
	if err != nil {
		return fmt.Errorf("failed to create %s: %w", path, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close %s: %w", path, cerr)
		}
		if err != nil {
			_ = dirfd.UnlinkAt(fd, EnvSecretsFile)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("failed to write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("failed to sync %s: %w", path, err)
	}
	return nil
}
