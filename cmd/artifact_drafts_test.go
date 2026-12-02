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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubReviewDraftArtifactService struct {
	hubclient.ArtifactService

	listResp    *hubclient.ArtifactReviewDraftListResponse
	listErr     error
	getResp     *hubclient.ArtifactReviewDraftResponse
	getErr      error
	getID       string
	deleteErr   error
	deleteID    string
	deleteRev   int
	deleteCalls int
}

func (s *stubReviewDraftArtifactService) ListReviewDrafts(_ context.Context) (*hubclient.ArtifactReviewDraftListResponse, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.listResp, nil
}

func (s *stubReviewDraftArtifactService) GetReviewDraft(_ context.Context, id string) (*hubclient.ArtifactReviewDraftResponse, error) {
	s.getID = id
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.getResp, nil
}

func (s *stubReviewDraftArtifactService) DeleteReviewDraft(_ context.Context, id string, expectRev int) error {
	s.deleteCalls++
	s.deleteID = id
	s.deleteRev = expectRev
	return s.deleteErr
}

func TestDraftPullFilenameTable(t *testing.T) {
	cases := []struct {
		name  string
		entry string
		want  string
	}{
		{"plain", "plan.md", "plan.md"},
		{"nested posix", "docs/specs/plan.md", "plan.md"},
		{"leading slash", "/etc/passwd", "passwd"},
		{"traversal posix", "../../etc/shadow", "shadow"},
		{"dotdot only", "..", "draft.md"},
		{"dot only", ".", "draft.md"},
		{"empty", "", "draft.md"},
		{"slashes only", "///", "draft.md"},
		{"windows backslash", `docs\specs\plan.md`, "plan.md"},
		{"windows drive full", `C:\Users\alice\plan.md`, "plan.md"},
		{"windows drive relative", `C:plan.md`, "plan.md"},
		{"windows drive bare", `C:`, "draft.md"},
		{"windows unc path", `\\server\share\dir\plan.md`, "plan.md"},
		{"windows traversal", `..\..\secret.md`, "secret.md"},
		{"windows reserved CON", "CON", "_CON"},
		{"windows reserved con.md", "con.md", "_con.md"},
		{"windows reserved NUL.txt", "NUL.txt", "_NUL.txt"},
		{"windows reserved PRN", "PRN", "_PRN"},
		{"windows reserved AUX", "AUX.md", "_AUX.md"},
		{"windows reserved COM1", "COM1", "_COM1"},
		{"windows reserved LPT9.md", "LPT9.md", "_LPT9.md"},
		{"windows reserved trailing dot", "NUL.", "_NUL"},
		{"illegal chars", `ab:c*d?e<f>g|h"i.md`, "ab_c_d_e_f_g_h_i.md"},
		{"control chars and nul", "plan\x00\x1f\n.md", "plan___.md"},
		{"trailing dots and spaces", "  plan.md...  ", "plan.md"},
		{"dots only", "...", "draft.md"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := draftPullFilename(tc.entry)
			assert.Equal(t, tc.want, got)
			assert.NotContains(t, got, "/")
			assert.NotContains(t, got, `\`)
			assert.NotEqual(t, ".", got)
			assert.NotEqual(t, "..", got)
			assert.NotEmpty(t, got)
		})
	}
}

func TestArtifactDraftsListFormatting(t *testing.T) {
	const id1 = "5f1c2d3e-1111-2222-3333-444455556666"
	const id2 = "5f1c2d3e-1111-2222-3333-444455557777"
	saved := time.Now().Add(-5 * time.Minute).UTC()

	svc := &stubReviewDraftArtifactService{
		listResp: &hubclient.ArtifactReviewDraftListResponse{
			Drafts: []hubclient.ArtifactReviewDraftListItem{
				{
					ArtifactID: id1,
					Title:      "Architecture Plan",
					CurrentSeq: 3,
					Rev:        2,
					Base:       1,
					Entry:      "docs/plan.md",
					SavedAt:    saved,
					CreatedAt:  saved,
				},
				{
					ArtifactID: id2,
					Title:      "",
					CurrentSeq: 1,
					Rev:        1,
					Base:       1,
					Entry:      "notes.md",
					SavedAt:    saved,
					CreatedAt:  saved,
				},
			},
		},
	}

	var out bytes.Buffer
	require.NoError(t, listArtifactReviewDrafts(context.Background(), svc, &out, false))
	got := out.String()
	assert.Contains(t, got, "REF")
	assert.Contains(t, got, "TITLE")
	assert.Contains(t, got, "ENTRY")
	assert.Contains(t, got, "scion://artifact/"+id1)
	assert.Contains(t, got, "Architecture Plan")
	assert.Contains(t, got, "v1 (latest v3)")
	assert.Contains(t, got, "scion://artifact/"+id2)

	// JSON output.
	out.Reset()
	require.NoError(t, listArtifactReviewDrafts(context.Background(), svc, &out, true))
	var decoded hubclient.ArtifactReviewDraftListResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	require.Len(t, decoded.Drafts, 2)
	assert.Equal(t, id1, decoded.Drafts[0].ArtifactID)

	// Empty state.
	svc.listResp = &hubclient.ArtifactReviewDraftListResponse{}
	out.Reset()
	require.NoError(t, listArtifactReviewDrafts(context.Background(), svc, &out, false))
	assert.Contains(t, out.String(), "No saved review drafts.")

	// Nil response from service returns error rather than panicking.
	svc.listErr = nil
	svc.listResp = nil
	require.Error(t, listArtifactReviewDrafts(context.Background(), svc, &out, false))

	// Error propagation (e.g. experiment off / 404): must mention
	// hub.artifacts_review_drafts and must not claim an artifact does not exist.
	svc.listErr = &apiclient.APIError{StatusCode: http.StatusNotFound, Code: apiclient.ErrCodeNotFound, Message: "not found"}
	err := listArtifactReviewDrafts(context.Background(), svc, &out, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub.artifacts_review_drafts")
	assert.NotContains(t, err.Error(), "The artifact does not exist")
}

func TestArtifactDraftsPullWritesPrivateFileAndRefusesOverwrite(t *testing.T) {
	const artID = "5f1c2d3e-1111-2222-3333-444455556666"
	const draftBody = "# Plan\n\nWe {~~ship~>launch~~} soon.{>>confirm<<}\n"
	dir := t.TempDir()

	svc := &stubReviewDraftArtifactService{
		getResp: &hubclient.ArtifactReviewDraftResponse{
			Draft: &hubclient.ArtifactReviewDraft{
				Rev:   2,
				Base:  1,
				Entry: `docs\plan.md`,
				Body:  draftBody,
				Note:  "wip",
			},
			CurrentSeq: 2,
		},
	}

	// Pull into directory: derives safe filename "plan.md", writes private file.
	var out bytes.Buffer
	err := pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref: "scion://artifact/" + artID,
		Out: dir,
	})
	require.NoError(t, err)
	assert.Equal(t, artID, svc.getID)
	dest := filepath.Join(dir, "plan.md")
	gotBytes, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, draftBody, string(gotBytes))

	// File must be private (0600 on Unix; privatefs.CheckPrivate everywhere).
	f, err := os.Open(dest)
	require.NoError(t, err)
	assert.NoError(t, privatefs.CheckPrivate(f))
	if runtime.GOOS != "windows" {
		st, statErr := f.Stat()
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	}
	_ = f.Close()

	// Refuses to overwrite without --force.
	err = pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref:   artID,
		Out:   dest,
		Force: false,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--force")

	// Overwrites with --force and prints JSON metadata when requested.
	svc.getResp.Draft.Body = "# Updated draft\n"
	out.Reset()
	err = pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref:   artID,
		Out:   dest,
		Force: true,
		JSON:  true,
	})
	require.NoError(t, err)
	gotBytes, err = os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, "# Updated draft\n", string(gotBytes))
	var res pullArtifactReviewDraftResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &res))
	assert.Equal(t, artID, res.ArtifactID)
	assert.Equal(t, dest, res.Path)
	assert.Equal(t, len("# Updated draft\n"), res.Bytes)

	// Nil response from service returns clear error rather than panicking.
	svc.getResp = nil
	err = pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref: artID,
		Out: filepath.Join(dir, "nil.md"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no saved review draft")

	// No saved draft -> clear error.
	svc.getResp = &hubclient.ArtifactReviewDraftResponse{Draft: nil, CurrentSeq: 2}
	err = pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref: artID,
		Out: filepath.Join(dir, "none.md"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no saved review draft")

	// Cross-user / inaccessible denial (404 or 403) surfaces as error.
	svc.getErr = &apiclient.APIError{StatusCode: http.StatusForbidden, Message: "forbidden"}
	err = pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref: artID,
		Out: filepath.Join(dir, "denied.md"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forbidden")

	// Experiment-off 404 mentions hub.artifacts_review_drafts.
	svc.getErr = &apiclient.APIError{StatusCode: http.StatusNotFound, Code: apiclient.ErrCodeNotFound, Message: "not found"}
	err = pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref: artID,
		Out: filepath.Join(dir, "off.md"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub.artifacts_review_drafts")

	// @<seq> suffix is rejected explicitly without calling the Hub.
	svc.getID = ""
	svc.getErr = nil
	err = pullArtifactReviewDraft(context.Background(), svc, &out, pullArtifactReviewDraftParams{
		Ref: "scion://artifact/" + artID + "@2",
		Out: filepath.Join(dir, "seq.md"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "@2")
	assert.Empty(t, svc.getID)
}

func TestArtifactDraftsRm(t *testing.T) {
	const artID = "5f1c2d3e-1111-2222-3333-444455556666"
	svc := &stubReviewDraftArtifactService{}

	var out bytes.Buffer
	require.NoError(t, rmArtifactReviewDraft(context.Background(), svc, &out, rmArtifactReviewDraftParams{
		Ref: "scion://artifact/" + artID,
	}))
	assert.Equal(t, artID, svc.deleteID)
	assert.Equal(t, 0, svc.deleteRev)
	assert.Contains(t, out.String(), "Removed review draft")

	// Conditional delete with --rev and --json.
	out.Reset()
	require.NoError(t, rmArtifactReviewDraft(context.Background(), svc, &out, rmArtifactReviewDraftParams{
		Ref:    artID,
		Rev:    4,
		RevSet: true,
		JSON:   true,
	}))
	assert.Equal(t, 4, svc.deleteRev)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, true, decoded["deleted"])

	// Invalid --rev rejected before calling Hub.
	callsBefore := svc.deleteCalls
	err := rmArtifactReviewDraft(context.Background(), svc, &out, rmArtifactReviewDraftParams{
		Ref:    artID,
		Rev:    0,
		RevSet: true,
	})
	require.Error(t, err)
	assert.Equal(t, callsBefore, svc.deleteCalls)

	// Cross-user / conflict error propagated.
	svc.deleteErr = errors.New("403 forbidden")
	err = rmArtifactReviewDraft(context.Background(), svc, &out, rmArtifactReviewDraftParams{
		Ref: artID,
	})
	require.Error(t, err)

	// Experiment-off 404 mentions hub.artifacts_review_drafts.
	svc.deleteErr = &apiclient.APIError{StatusCode: http.StatusNotFound, Code: apiclient.ErrCodeNotFound, Message: "not found"}
	err = rmArtifactReviewDraft(context.Background(), svc, &out, rmArtifactReviewDraftParams{
		Ref: artID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub.artifacts_review_drafts")

	// @<seq> suffix is rejected explicitly without calling the Hub.
	callsBefore = svc.deleteCalls
	svc.deleteErr = nil
	err = rmArtifactReviewDraft(context.Background(), svc, &out, rmArtifactReviewDraftParams{
		Ref: "scion://artifact/" + artID + "@3",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "@3")
	assert.Equal(t, callsBefore, svc.deleteCalls)
}

func TestArtifactDraftsModes(t *testing.T) {
	for _, path := range []string{"artifact.drafts", "artifact.drafts.list", "artifact.drafts.pull", "artifact.drafts.rm"} {
		assert.True(t, agentAllowed[path], "%s must be in agentAllowed", path)
		assert.True(t, windowsAllowed[path], "%s must be in windowsAllowed", path)
	}
	for _, args := range [][]string{
		{"artifact", "drafts"},
		{"artifact", "drafts", "list"},
		{"artifact", "drafts", "pull"},
		{"artifact", "drafts", "rm"},
	} {
		_, _, err := rootCmd.Find(args)
		assert.NoError(t, err, "command %v is registered", args)
	}

	for _, mode := range []CLIMode{ModeHuman, ModeAgent} {
		root := &cobra.Command{Use: "scion"}
		art := &cobra.Command{Use: "artifact", Long: artifactCmd.Long}
		drafts := &cobra.Command{Use: "drafts"}
		drafts.AddCommand(&cobra.Command{Use: "list"})
		drafts.AddCommand(&cobra.Command{Use: "pull"})
		drafts.AddCommand(&cobra.Command{Use: "rm"})
		art.AddCommand(drafts)
		root.AddCommand(art)
		applyModeRestrictions(root, mode)

		names := collectCommandNames(root)
		for _, want := range []string{"artifact.drafts", "artifact.drafts.list", "artifact.drafts.pull", "artifact.drafts.rm"} {
			assert.True(t, slices.Contains(names, want), "%s in %s mode", want, mode)
		}
		assert.True(t, containsLine(art.Long, "scion artifact drafts [list|pull|rm]"), "drafts help line in %s mode", mode)
	}
}
