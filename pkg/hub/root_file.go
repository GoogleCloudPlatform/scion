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

package hub

import (
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

// writeRootFile replaces name in root with content (mode 0644), atomically,
// through scionfs.FromRoot(...).WriteFileAtomic(...). Symlinks, hard links,
// FIFOs, directories, and invalid paths are refused without following links
// or leaving temporary files behind.
func writeRootFile(root *os.Root, name, content string) error {
	dir, err := scionfs.FromRoot(root, "", scionfs.Options{
		Policy:       scionfs.PolicyProjectReadOnly,
		ExplicitMode: true,
	})
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()

	return dir.WriteFileAtomic(name, []byte(content), 0o644)
}
