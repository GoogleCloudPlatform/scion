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

package tmuxdeliver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

func acquireDeliverLock(_ context.Context, _ string, _, _ int, _ time.Time, _ func() time.Time, _ func(context.Context, time.Duration) bool) (func(), error) {
	return nil, fmt.Errorf("deliver lock: %w on this platform", errors.ErrUnsupported)
}

func writeFileNoFollow(path string, data []byte, perm os.FileMode, _, _ int) error {
	return os.WriteFile(path, data, perm)
}

func readRegularFileBounded(path string, maxBytes int64) (string, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxBytes {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(b)) > maxBytes {
		return "", false
	}
	return string(b), true
}
