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

package runtimebroker

import (
	"fmt"
	"io"
)

// maxWorkstationGcloudADCBytes bounds the size of a workstation gcloud ADC file
// read or accepted for auto-injection.
const maxWorkstationGcloudADCBytes int64 = 1 << 20 // 1 MiB

// isReadableRegularFile reports whether path resolves (following symlinks) to a
// regular file within maxWorkstationGcloudADCBytes that can be opened for
// reading without blocking.
func isReadableRegularFile(path string) bool {
	f, info, err := openReadableRegularFile(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return info.Size() <= maxWorkstationGcloudADCBytes
}

// readRegularFileBounded opens path without blocking, verifies via fstat that
// it is a regular file, and reads at most maxBytes bytes.
func readRegularFileBounded(path string, maxBytes int64) ([]byte, error) {
	f, info, err := openReadableRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file size %d exceeds limit %d", info.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file content exceeds limit %d", maxBytes)
	}
	return data, nil
}
