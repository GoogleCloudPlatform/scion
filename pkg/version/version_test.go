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

package version

import (
	"runtime/debug"
	"testing"
)

func TestGetCommitAndShort_Fallbacks(t *testing.T) {
	origVersion, origCommit, origRead := Version, Commit, readBuildInfo
	t.Cleanup(func() {
		Version = origVersion
		Commit = origCommit
		readBuildInfo = origRead
	})

	const vcsSHA = "444807c229190123456789abcdef0123456789ab"
	const ldflagSHA = "a187a818e006abcdef0123456789abcdef012345"

	t.Run("uses vcs.revision when ldflags Commit is empty", func(t *testing.T) {
		Version = ""
		Commit = ""
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: vcsSHA},
				},
			}, true
		}
		if got := GetCommit(); got != vcsSHA {
			t.Fatalf("GetCommit() = %q, want %q", got, vcsSHA)
		}
		if got := Short(); got != vcsSHA[:8] {
			t.Fatalf("Short() = %q, want %q", got, vcsSHA[:8])
		}
	})

	t.Run("prefers ldflags Commit over vcs.revision", func(t *testing.T) {
		Version = ""
		Commit = ldflagSHA
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: vcsSHA},
				},
			}, true
		}
		if got := GetCommit(); got != ldflagSHA {
			t.Fatalf("GetCommit() = %q, want %q", got, ldflagSHA)
		}
		if got := Short(); got != ldflagSHA[:8] {
			t.Fatalf("Short() = %q, want %q", got, ldflagSHA[:8])
		}
	})

	t.Run("returns unknown when neither Commit nor vcs.revision is set", func(t *testing.T) {
		Version = ""
		Commit = ""
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{}, true
		}
		if got := GetCommit(); got != "unknown" {
			t.Fatalf("GetCommit() = %q, want %q", got, "unknown")
		}
		if got := Short(); got != "unknown" {
			t.Fatalf("Short() = %q, want %q", got, "unknown")
		}
	})
}
