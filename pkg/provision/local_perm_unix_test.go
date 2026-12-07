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

package provision

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestProvisionShared_LocalBackendNeverCreatesGroupWritableParents(t *testing.T) {
	oldUmask := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(oldUmask) })

	root := t.TempDir()
	projDir := filepath.Join(root, "projects", "demo")
	hostPath := filepath.Join(projDir, "workspace")
	sharedBase := filepath.Join(root, "project-configs", "demo__12345678", "shared-dirs")
	sharedLeaf := filepath.Join(sharedBase, "cache")

	err := ProvisionShared(ProvisionInput{
		Ctx:       context.Background(),
		ProjectID: "12345678-1234-1234-1234-123456789abc",
		Mode:      store.SharingModeSharedPlain,
		Resolved: ResolvedWorkspace{
			HostPath: hostPath,
			Backend:  "local",
			SharedDirs: map[string]ResolvedSharedDir{
				"cache": {HostPath: sharedLeaf},
			},
		},
	})
	if err != nil {
		t.Fatalf("ProvisionShared(local): %v", err)
	}

	for _, dir := range []string{projDir, hostPath, sharedBase, sharedLeaf} {
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", dir, err)
		}
		if perm := info.Mode().Perm(); perm&0o022 != 0 {
			t.Fatalf("local backend created %s with mode %04o (group/world writable)", dir, perm)
		}
	}
}
