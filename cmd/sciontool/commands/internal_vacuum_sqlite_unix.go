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

package commands

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// setProcessFsizeLimit lowers RLIMIT_FSIZE to maxBytes on the current process
// and installs a SIGXFSZ signal notification channel. Go's runtime catches
// SIGXFSZ (so write returns EFBIG, which modernc/sqlite surfaces as generic
// SQLITE_IOERR_WRITE); checking hitFsize() lets the caller classify RLIMIT
// breaches with kernel certainty without conflating unrelated SQLITE_IOERRs.
func setProcessFsizeLimit(maxBytes int64) (hitFsize func() bool, cleanup func(), err error) {
	if maxBytes <= 0 {
		return func() bool { return false }, func() {}, nil
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGXFSZ)
	lim := &unix.Rlimit{
		Cur: uint64(maxBytes),
		Max: uint64(maxBytes),
	}
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, lim); err != nil {
		signal.Stop(sigCh)
		return nil, nil, err
	}
	return func() bool {
		select {
		case <-sigCh:
			return true
		default:
			return false
		}
	}, func() { signal.Stop(sigCh) }, nil
}
