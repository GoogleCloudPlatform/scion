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

//go:build !unix

package telemetry

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxOutboxMetaReadBytes int64 = 1 << 20

type outboxFileStat struct {
	size    int64
	modTime time.Time
	isDir   bool
	isReg   bool
	isLink  bool
	nlink   uint64
}

func computeOutboxAnchor(dir string) (string, []string, error) {
	if dir == "" {
		return "", nil, errors.New("analytics outbox: empty directory")
	}
	return filepath.Dir(filepath.Dir(filepath.Clean(dir))), nil, nil
}

func splitRelParts(rel string) ([]string, error) {
	if rel == "" || rel == "." {
		return nil, nil
	}
	return strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/"), nil
}

func errOutboxUnsupported() error {
	return fmt.Errorf("analytics outbox: %w on this platform", errors.ErrUnsupported)
}

func (o *AnalyticsOutbox) anchorParts() (string, []string, error) {
	if o.anchorBase != "" {
		return o.anchorBase, o.anchorRel, nil
	}
	return computeOutboxAnchor(o.dir)
}

func (o *AnalyticsOutbox) labelPathFor(relDir []string, leaf string) string {
	parts := make([]string, 0, 1+len(relDir)+1)
	parts = append(parts, o.dir)
	parts = append(parts, relDir...)
	if leaf != "" {
		parts = append(parts, leaf)
	}
	return filepath.Join(parts...)
}

func (o *AnalyticsOutbox) relDirForPath(targetDir string) ([]string, error) {
	rel, err := filepath.Rel(o.dir, targetDir)
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: resolve relative dir: %w", err)
	}
	return splitRelParts(rel)
}

func (o *AnalyticsOutbox) ensureDirChain(...string) error {
	return errOutboxUnsupported()
}

func (o *AnalyticsOutbox) openCreateOwned(string, int) (*os.File, bool, error) {
	return nil, false, errOutboxUnsupported()
}

func (o *AnalyticsOutbox) openRegularIn([]string, string, int) (*os.File, error) {
	return nil, errOutboxUnsupported()
}

func (o *AnalyticsOutbox) readFileIn([]string, string, int64) ([]byte, error) {
	return nil, errOutboxUnsupported()
}

func (o *AnalyticsOutbox) statRegularIn([]string, string) (outboxFileStat, error) {
	return outboxFileStat{}, errOutboxUnsupported()
}

func (o *AnalyticsOutbox) lstatIn([]string, string) (outboxFileStat, error) {
	return outboxFileStat{}, errOutboxUnsupported()
}

func (o *AnalyticsOutbox) readDirIn([]string) ([]fs.DirEntry, error) {
	return nil, errOutboxUnsupported()
}

func (o *AnalyticsOutbox) removeFileIn([]string, string) error {
	return errOutboxUnsupported()
}

func (o *AnalyticsOutbox) removeDirIn([]string, string) error {
	return errOutboxUnsupported()
}

func (o *AnalyticsOutbox) renameFileIn([]string, string, []string, string) error {
	return errOutboxUnsupported()
}

func (o *AnalyticsOutbox) linkFileNoFollow(string, string) error {
	return errOutboxUnsupported()
}

func (o *AnalyticsOutbox) openReadyFileNoFollow(string) (readyFile, error) {
	return nil, errOutboxUnsupported()
}

func (o *AnalyticsOutbox) writeFileFromCommitIn([]string, string, func(io.Writer) error, func(link func(dst string) error) error) error {
	return errOutboxUnsupported()
}

func (o *AnalyticsOutbox) syncDirIn([]string) error {
	return errOutboxUnsupported()
}

func (o *AnalyticsOutbox) removeIndexBatchLocked([]indexAge) (int, error) {
	return 0, errOutboxUnsupported()
}

func statHubMarkerNoFollow(string, string) bool {
	return false
}

func clearHubMarkersNoFollow(string) {}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("analytics outbox: syncing %s: %w", dir, err)
	}
	return nil
}
