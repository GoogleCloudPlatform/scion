//go:build unix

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

package stream

import (
	"fmt"
	"os"
)

// openUnlinkedSpoolFile creates a private temporary file in dir and
// immediately unlinks its directory entry so no sibling process (including a
// same-UID converter subprocess with non-zero RLIMIT_FSIZE) can open or
// overwrite the spool by path. The open file descriptor remains usable for
// both writes and seek-and-read until closed.
func openUnlinkedSpoolFile(dir, pattern string) (*os.File, string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, "", err
	}
	name := f.Name()
	if err := os.Remove(name); err != nil {
		_ = f.Close()
		return nil, "", fmt.Errorf("unlink spool file %s: %w", name, err)
	}
	return f, "", nil
}
