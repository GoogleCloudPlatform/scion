//go:build !unix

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

import "os"

// OpenUnlinkedSpoolFile creates a temporary spool file in dir. On non-Unix
// platforms where an open file cannot be unlinked while held, it returns the
// file path so callers can remove it on Close; integrity is still enforced via
// the parent's in-memory SHA-256 and byte-count verification on read-back.
func OpenUnlinkedSpoolFile(dir, pattern string) (*os.File, string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, "", err
	}
	return f, f.Name(), nil
}

func maxUnlinkedStepFDsForProcess() int {
	return 64
}
