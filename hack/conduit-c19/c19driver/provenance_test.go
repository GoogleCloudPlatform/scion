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

package c19driver

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadBinaryProvenance_SourcesAndMismatch(t *testing.T) {
	origRead := readBuildInfo
	origLD := BuildCandidateSHA
	t.Cleanup(func() {
		readBuildInfo = origRead
		BuildCandidateSHA = origLD
	})

	t.Run("vcs_revision_available", func(t *testing.T) {
		BuildCandidateSHA = ""
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				GoVersion: "go1.26.11",
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "c91627855dbffde889053aa49f3c0f0b5397c7fc"},
					{Key: "vcs.time", Value: "2026-11-29T19:00:00Z"},
					{Key: "vcs.modified", Value: "false"},
				},
			}, true
		}
		p := ReadBinaryProvenance()
		assert.Equal(t, "vcs", p.BuildRevisionSource)
		assert.Equal(t, "c91627855dbffde889053aa49f3c0f0b5397c7fc", p.BuildRevision)
		assert.Equal(t, "c91627855dbffde889053aa49f3c0f0b5397c7fc", p.BuildVCSRevision)
		assert.Equal(t, "2026-11-29T19:00:00Z", p.BuildVCSTime)
		require.NotNil(t, p.BuildVCSModified)
		assert.False(t, *p.BuildVCSModified)
		assert.Equal(t, "go1.26.11", p.GoVersion)

		matched := evaluateProvenance("c91627855dbffde889053aa49f3c0f0b5397c7fc", p)
		assert.False(t, matched.Mismatch)
		assert.Empty(t, matched.MismatchDetail)

		mismatched := evaluateProvenance("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", p)
		assert.True(t, mismatched.Mismatch)
		assert.Contains(t, mismatched.MismatchDetail, "does not match")
	})

	t.Run("buildvcs_false_unavailable", func(t *testing.T) {
		BuildCandidateSHA = ""
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{GoVersion: "go1.26.11"}, true
		}
		p := ReadBinaryProvenance()
		assert.Equal(t, "unavailable", p.BuildRevisionSource)
		assert.Empty(t, p.BuildRevision)
		assert.Empty(t, p.BuildVCSRevision)

		ev := evaluateProvenance("c91627855dbffde889053aa49f3c0f0b5397c7fc", p)
		assert.False(t, ev.Mismatch)
		assert.Equal(t, "c91627855dbffde889053aa49f3c0f0b5397c7fc", ev.CandidateSHA)
	})

	t.Run("ldflags_injected_used_and_crosschecked", func(t *testing.T) {
		BuildCandidateSHA = "abcdef1234567890abcdef1234567890abcdef12"
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{GoVersion: "go1.26.11"}, true
		}
		p := ReadBinaryProvenance()
		assert.Equal(t, "ldflags", p.BuildRevisionSource)
		assert.Equal(t, "abcdef1234567890abcdef1234567890abcdef12", p.BuildRevision)

		okEv := evaluateProvenance("abcdef1234", p)
		assert.False(t, okEv.Mismatch)

		badEv := evaluateProvenance("0000000000", p)
		assert.True(t, badEv.Mismatch)
		assert.Contains(t, badEv.MismatchDetail, "ldflags")
	})
}
