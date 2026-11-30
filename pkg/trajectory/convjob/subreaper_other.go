//go:build !linux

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

package convjob

import (
	"context"
	"time"
)

// enableChildSubreaper is a Linux-only containment primitive
// (PR_SET_CHILD_SUBREAPER). Production convert jobs run in Linux containers;
// on non-Linux platforms (such as local macOS/Windows development builds),
// subreaper isolation is unavailable, so output integrity relies on unlinked
// output file descriptors (on Unix) and parent-memory size+SHA-256 verification
// on read-back before upload.
func enableChildSubreaper() error {
	return nil
}

// killAndReapAllDescendants is a documented no-op on non-Linux platforms where
// PR_SET_CHILD_SUBREAPER and /proc are unavailable.
func killAndReapAllDescendants(_ context.Context, _ time.Duration) error {
	return nil
}
