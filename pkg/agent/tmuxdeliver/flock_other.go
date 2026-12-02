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
	"io"
	"os"
	"sync"
	"time"
)

const lockPollInterval = 25 * time.Millisecond

var processDeliverLocks sync.Map // map[string]chan struct{}

// acquireDeliverLock provides an in-process per-path semaphore on non-Unix
// platforms (where sciontool does not run in production, but host-side unit
// tests exercise control/deliver and tmuxdeliver). It respects ctx, deadline,
// and the injectable now/sleep hooks without touching the filesystem.
func acquireDeliverLock(ctx context.Context, path string, _, _ int, deadline time.Time, now func() time.Time, sleep func(context.Context, time.Duration) bool) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	actual, _ := processDeliverLocks.LoadOrStore(path, make(chan struct{}, 1))
	sem := actual.(chan struct{})
	for {
		select {
		case sem <- struct{}{}:
			var once sync.Once
			return func() {
				once.Do(func() { <-sem })
			}, nil
		default:
		}
		wait := lockPollInterval
		if !deadline.IsZero() {
			rem := deadline.Sub(now())
			if rem <= 0 {
				return nil, context.DeadlineExceeded
			}
			wait = min(wait, rem)
		}
		if !sleep(ctx, wait) {
			return nil, ctx.Err()
		}
	}
}

func writeFileNoFollow(path string, data []byte, perm os.FileMode, _, _ int) error {
	return os.WriteFile(path, data, perm)
}

// ReadRegularFileBounded reads up to maxBytes from a regular file at path
// without following a symlink at the leaf.
func ReadRegularFileBounded(path string, maxBytes int64) (string, bool) {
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
