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

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifactDraftsPullForceReplaces0644AndSymlinkUnix(t *testing.T) {
	const artID = "5f1c2d3e-1111-2222-3333-444455556666"
	const draftBody = "# Private Review Draft\n"
	dir := t.TempDir()

	svc := &stubReviewDraftArtifactService{
		getResp: &hubclient.ArtifactReviewDraftResponse{
			Draft: &hubclient.ArtifactReviewDraft{
				Rev:   1,
				Base:  1,
				Entry: "plan.md",
				Body:  draftBody,
			},
			CurrentSeq: 1,
		},
	}

	// 1. Existing world-readable 0644 file overwritten with --force must become 0600.
	dest := filepath.Join(dir, "plan.md")
	require.NoError(t, os.WriteFile(dest, []byte("old public contents"), 0o644))
	require.NoError(t, os.Chmod(dest, 0o644)) // ensure umask didn't mask it

	var out bytes.Buffer
	require.NoError(t, pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref:   artID,
		Out:   dest,
		Force: true,
	}))

	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, draftBody, string(got))

	f, err := os.Open(dest)
	require.NoError(t, err)
	assert.NoError(t, privatefs.CheckPrivate(f))
	st, err := f.Stat()
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	_ = f.Close()

	// 2. Existing leaf symlink overwritten with --force must replace the link
	// atomically without modifying the symlink target.
	victim := filepath.Join(dir, "victim.txt")
	require.NoError(t, os.WriteFile(victim, []byte("DO-NOT-TOUCH"), 0o644))
	linkPath := filepath.Join(dir, "link.md")
	require.NoError(t, os.Symlink(victim, linkPath))

	out.Reset()
	require.NoError(t, pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref:   artID,
		Out:   linkPath,
		Force: true,
	}))

	// Symlink target must be untouched.
	victimBytes, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "DO-NOT-TOUCH", string(victimBytes))

	// linkPath must now be a private regular file (not a symlink) with the draft body.
	lst, err := os.Lstat(linkPath)
	require.NoError(t, err)
	assert.True(t, lst.Mode().IsRegular(), "expected regular file after --force over symlink, got mode %v", lst.Mode())
	assert.Equal(t, os.FileMode(0o600), lst.Mode().Perm())
	linkBytes, err := os.ReadFile(linkPath)
	require.NoError(t, err)
	assert.Equal(t, draftBody, string(linkBytes))
}
