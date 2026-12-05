// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build unix

package agent

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// hostStateNoFollowParent is passed as agentinfolock.Options.NoFollowParent.
// UpdateHostState gives agentinfolock the lock path below the resolved
// root, so the walk from / meets no symlink above the root. A symlink
// below the root has already been refused by openHostStateDir before the
// lock is taken.
const hostStateNoFollowParent = true

// hostStateDir is agentDir opened once via scionfs.OpenBelow: the resolved
// trusted root, then each component below it with
// openat(O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK). Every later operation on
// HostStateFile (open, atomic temp create, fsync, rename) goes through the
// pinned scionfs.Dir handle, so a symlink swapped into the path afterwards is
// not followed either.
type hostStateDir struct {
	dir  *scionfs.Dir
	path string // agentDir, for messages
}

// openHostStateDir opens l.root (already resolved, so no symlink is met)
// and walks l.rel without following a symlink. A symlink in any component
// below the root makes it fail. A missing component gives an error that
// matches fs.ErrNotExist.
func openHostStateDir(l hostStateLayout) (*hostStateDir, error) {
	opts := scionfs.Options{
		Policy:       scionfs.PolicyPrivateState,
		MaxReadBytes: maxHostStateSize,
		Protection:   privatefs.Private,
	}
	dir, err := scionfs.OpenBelow(l.root, path.Join(l.rel...), opts)
	if err != nil {
		if errors.Is(err, scionfs.ErrSymlink) || errors.Is(err, scionfs.ErrNotDirectory) {
			cur := l.root
			for i, name := range l.rel {
				cur = filepath.Join(cur, name)
				fi, lErr := os.Lstat(cur)
				if lErr != nil {
					break
				}
				if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
					return nil, hostStateComponentErr(cur, i, fi.Mode(), true, err)
				}
			}
		}
		return nil, fmt.Errorf("host state dir: %w", err)
	}
	return &hostStateDir{dir: dir, path: l.agentDir()}, nil
}

func (d *hostStateDir) close() { _ = d.dir.Close() }

// openFile opens HostStateFile read-only via scionfs.Dir.OpenRead, refusing
// symlinks, non-regular files (including FIFOs without blocking), hard links,
// and foreign-owned or group/world-writable files.
func (d *hostStateDir) openFile() (*os.File, error) {
	target := filepath.Join(d.path, HostStateFile)
	for attempt := 0; attempt < 8; attempt++ {
		f, _, err := d.dir.OpenRead(HostStateFile)
		if err == nil {
			return f, nil
		}
		// A concurrent atomic rename between openat and fstat leaves the
		// opened inode with link count 0; retry on the newly renamed entry.
		if errors.Is(err, scionfs.ErrHardLinked) && strings.Contains(err.Error(), "link count 0") {
			continue
		}
		switch {
		case errors.Is(err, scionfs.ErrSymlink):
			return nil, fmt.Errorf("%w: %s", errHostStateSymlink, target)
		case errors.Is(err, scionfs.ErrNotRegular):
			return nil, fmt.Errorf("%w: %s", errHostStateNotRegular, target)
		case errors.Is(err, scionfs.ErrTooLarge):
			return nil, fmt.Errorf("%w: %s", errHostStateTooLarge, target)
		default:
			return nil, err
		}
	}
	f, _, err := d.dir.OpenRead(HostStateFile)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// writeFile writes data to HostStateFile via scionfs.Dir.WriteFileAtomic on
// the pinned agentDir handle: an O_CREAT|O_EXCL|O_NOFOLLOW temp file with mode
// 0600 (privatefs.Private), fsync, renameat over the leaf, and parent fsync.
func (d *hostStateDir) writeFile(data []byte) error {
	for attempt := 0; attempt < 8; attempt++ {
		err := d.dir.WriteFileAtomic(HostStateFile, data, 0o600)
		if err == nil {
			return nil
		}
		// A concurrent unlocked atomic rename can transiently leave the
		// replaced entry with link count 0 during fstatat; retry cleanly.
		if errors.Is(err, scionfs.ErrHardLinked) && strings.Contains(err.Error(), "link count 0") {
			continue
		}
		return err
	}
	return d.dir.WriteFileAtomic(HostStateFile, data, 0o600)
}
