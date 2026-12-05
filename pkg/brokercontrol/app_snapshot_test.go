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

package brokercontrol

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVolumeAllowedReadOnly_AppSnapshotCache(t *testing.T) {
	globalDir := t.TempDir()
	snapDir := filepath.Join(globalDir, "cache", "apps", "snapshots", "sha256:0123456789abcdef")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		t.Fatal(err)
	}
	snapDirHyphen := filepath.Join(globalDir, "cache", "apps", "snapshots", "sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err := os.MkdirAll(snapDirHyphen, 0o755); err != nil {
		t.Fatal(err)
	}
	blobsDir := filepath.Join(globalDir, "cache", "apps", "blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if VolumeAllowed(snapDir, globalDir) {
		t.Fatal("VolumeAllowed (RW) must refuse cache/apps/snapshots/<digest>")
	}
	if VolumeAllowed(snapDirHyphen, globalDir) {
		t.Fatal("VolumeAllowed (RW) must refuse cache/apps/snapshots/sha256-<hex>")
	}
	if !VolumeAllowedReadOnly(snapDir, globalDir) {
		t.Fatal("VolumeAllowedReadOnly (RO) must admit cache/apps/snapshots/<digest>")
	}
	if !VolumeAllowedReadOnly(snapDirHyphen, globalDir) {
		t.Fatal("VolumeAllowedReadOnly (RO) must admit cache/apps/snapshots/sha256-<hex>")
	}
	if VolumeAllowedReadOnly(blobsDir, globalDir) {
		t.Fatal("VolumeAllowedReadOnly must refuse cache/apps/blobs")
	}
	if VolumeAllowedReadOnly(filepath.Join(globalDir, "cache", "apps", "snapshots"), globalDir) {
		t.Fatal("VolumeAllowedReadOnly must refuse bare cache/apps/snapshots parent")
	}
}
