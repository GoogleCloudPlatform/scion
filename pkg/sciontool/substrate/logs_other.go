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

package substrate

import (
	"errors"
	"fmt"
)

// readLogFileTail fails closed on non-unix platforms: symlink-safe descriptor
// reads (openat/O_NOFOLLOW + fstat Nlink) require unix primitives.
func readLogFileTail(path string, maxBytes int64, lines int) (string, bool, error) {
	return "", false, fmt.Errorf("substrate: log reading: %w on this platform", errors.ErrUnsupported)
}
