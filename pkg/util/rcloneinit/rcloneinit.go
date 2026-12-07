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

// Package rcloneinit suppresses the directory-creation side effect in
// github.com/rclone/rclone/fs/config's package init.
//
// When rclone's fs/config initializes, makeConfigPath looks for an existing
// rclone.conf across its known locations and, if none exists, calls MkdirAll
// on the default config directory (~/.config/rclone, $XDG_CONFIG_HOME/rclone,
// or %APPDATA%\rclone on Windows) unless RCLONE_CONFIG is present in the
// environment or --config is in os.Args. Because scion links rclone
// transitively, every scion invocation — including scion --version — would
// otherwise create the rclone config directory before main runs.
//
// Importing this package from main guarantees its init runs before
// github.com/rclone/rclone/fs/config's init: this package imports only the
// standard library, and its import path
// ("github.com/GoogleCloudPlatform/scion/pkg/util/rcloneinit") sorts
// lexicographically before "github.com/rclone/rclone/fs/config" under Go's
// deterministic package initialization order.
//
// When RCLONE_CONFIG is not already set, init sets it temporarily to
// os.DevNull so rclone skips MkdirAll while still finding any existing
// rclone.conf first. Calling Restore at the start of main removes the
// temporary variable before any command runs or child process is spawned,
// leaving user-supplied RCLONE_CONFIG values untouched.
package rcloneinit

import (
	"os"
	"sync"
)

const envVar = "RCLONE_CONFIG"

var (
	mu       sync.Mutex
	injected bool
)

func init() {
	suppress()
}

// suppress sets RCLONE_CONFIG to os.DevNull if it is not already present in
// the process environment. Using os.DevNull (non-empty on both Unix and
// Windows) satisfies rclone's os.LookupEnv("RCLONE_CONFIG") check without
// creating any files or directories.
func suppress() {
	mu.Lock()
	defer mu.Unlock()
	if _, ok := os.LookupEnv(envVar); !ok {
		if err := os.Setenv(envVar, os.DevNull); err == nil {
			injected = true
		}
	}
}

// Restore unsets RCLONE_CONFIG if and only if this package set it during init.
// Call it at the start of main before executing commands or spawning child
// processes so the inherited process environment is preserved unchanged.
func Restore() {
	mu.Lock()
	defer mu.Unlock()
	if injected {
		_ = os.Unsetenv(envVar)
		injected = false
	}
}
