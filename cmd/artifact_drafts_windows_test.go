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

//go:build windows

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

func TestWindowsArtifactDraftsPullForcePrivate(t *testing.T) {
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

	dest := filepath.Join(dir, "plan.md")
	require.NoError(t, os.WriteFile(dest, []byte("old contents"), 0o644))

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
	defer func() { _ = f.Close() }()
	assert.NoError(t, privatefs.CheckPrivate(f))
}
