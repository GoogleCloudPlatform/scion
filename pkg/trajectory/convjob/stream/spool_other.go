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
// platforms where O_TMPFILE and open-file unlink are unavailable, it returns
// the file path so callers can remove it on Close; in-place tampering is
// detected by parent-held size+SHA-256 verification on read-back (failing
// closed with ErrSpoolIntegrity) rather than prevented by path absence.
func OpenUnlinkedSpoolFile(dir, pattern string) (*os.File, string, error) {
	f, namedPath, _, err := OpenUnlinkedSpoolFileWithMode(dir, pattern)
	return f, namedPath, err
}

// OpenUnlinkedSpoolFileWithMode behaves like OpenUnlinkedSpoolFile and also
// reports SpoolModeNamed.
func OpenUnlinkedSpoolFileWithMode(dir, pattern string) (*os.File, string, string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, "", "", err
	}
	return f, f.Name(), SpoolModeNamed, nil
}

func maxUnlinkedStepFDsForProcess() int {
	return 64
}
