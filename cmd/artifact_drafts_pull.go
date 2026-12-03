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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/spf13/cobra"
)

var (
	artifactDraftsPullOut   string
	artifactDraftsPullForce bool
	artifactDraftsPullJSON  bool
)

var artifactDraftsPullCmd = &cobra.Command{
	Use:   "pull <ref>",
	Short: "Pull your saved review draft to a private local file",
	Long: `Fetch your saved review draft for an artifact and write its body to a
private local file (mode 0600 on Unix, owner-only ACL on Windows).

When --out is omitted, the file name is derived safely from the draft's entry
path in the current directory. When --out names an existing directory (or ends
with a path separator), the derived file name is placed inside that directory.
Existing files are never overwritten unless --force is given.

Examples:
  scion artifact drafts pull scion://artifact/5f1c2d3e-...
  scion artifact drafts pull scion://artifact/5f1c2d3e-... --out ./review.md
  scion artifact drafts pull scion://artifact/5f1c2d3e-... --force`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		_, client, _, err := requireArtifactHubClient()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
		defer cancel()
		return pullArtifactReviewDraft(ctx, client.Artifacts(), cmd.OutOrStdout(), pullArtifactReviewDraftParams{
			Ref:   args[0],
			Out:   artifactDraftsPullOut,
			Force: artifactDraftsPullForce,
			JSON:  artifactDraftsPullJSON || isJSONOutput(),
		})
	},
}

func init() {
	artifactDraftsPullCmd.Flags().StringVar(&artifactDraftsPullOut, "out", "", "Output file path or directory (default: safe file name from entry in current directory)")
	artifactDraftsPullCmd.Flags().BoolVar(&artifactDraftsPullForce, "force", false, "Overwrite the destination file if it already exists")
	artifactDraftsPullCmd.Flags().BoolVar(&artifactDraftsPullJSON, "json", false, "Print pull metadata as JSON")
	artifactDraftsCmd.AddCommand(artifactDraftsPullCmd)
}

type pullArtifactReviewDraftParams struct {
	Ref   string
	Out   string
	Force bool
	JSON  bool
}

type pullArtifactReviewDraftResult struct {
	ArtifactID string `json:"artifactId"`
	Path       string `json:"path"`
	Entry      string `json:"entry"`
	Base       int    `json:"base"`
	CurrentSeq int    `json:"currentSeq"`
	Rev        int    `json:"rev"`
	Bytes      int    `json:"bytes"`
}

func pullArtifactReviewDraft(ctx context.Context, svc hubclient.ArtifactService, out io.Writer, p pullArtifactReviewDraftParams) error {
	id, seq, err := artifacts.ParseRef(p.Ref)
	if err != nil {
		return err
	}
	if seq != 0 {
		return fmt.Errorf("review drafts are per artifact, not per version; give the reference without @%d", seq)
	}
	resp, err := svc.GetReviewDraft(ctx, id)
	if err != nil {
		return fmt.Errorf("get review draft: %w%s", err, reviewDraftErrorHint(err, false))
	}
	if resp == nil || resp.Draft == nil {
		return fmt.Errorf("no saved review draft for %s", artifacts.FormatRef(id, 0))
	}

	destPath, err := resolveDraftPullDest(p.Out, resp.Draft.Entry)
	if err != nil {
		return err
	}
	data := []byte(resp.Draft.Body)
	if err := writePrivateDraftFile(destPath, data, p.Force); err != nil {
		return err
	}

	res := pullArtifactReviewDraftResult{
		ArtifactID: id,
		Path:       destPath,
		Entry:      resp.Draft.Entry,
		Base:       resp.Draft.Base,
		CurrentSeq: resp.CurrentSeq,
		Rev:        resp.Draft.Rev,
		Bytes:      len(data),
	}
	if p.JSON {
		return writeJSONTo(out, res)
	}
	_, _ = fmt.Fprintf(out, "Saved draft (base v%d, rev %d) to %s (%d bytes, %s)\n",
		resp.Draft.Base, resp.Draft.Rev, destPath, len(data), privatefs.Describe(privatefs.Private))
	return nil
}

// resolveDraftPullDest resolves the destination file path from --out and the
// draft's entry path. When outPath is empty, it returns the sanitized base
// filename in the current working directory. When outPath ends with a path
// separator or names an existing directory, the sanitized filename is joined
// inside that directory.
func resolveDraftPullDest(outPath, entry string) (string, error) {
	safeName := draftPullFilename(entry)
	if outPath == "" {
		return safeName, nil
	}
	if strings.HasSuffix(outPath, "/") || strings.HasSuffix(outPath, "\\") || strings.HasSuffix(outPath, string(filepath.Separator)) {
		return filepath.Join(outPath, safeName), nil
	}
	if st, err := os.Stat(outPath); err == nil && st.IsDir() {
		return filepath.Join(outPath, safeName), nil
	}
	return outPath, nil
}

// writePrivateDraftFile writes data to destPath using privatefs with owner-only
// permissions. When force is false, it creates the file exclusively (O_EXCL)
// and refuses to overwrite an existing file or symlink.
func writePrivateDraftFile(destPath string, data []byte, force bool) error {
	dir := filepath.Dir(destPath)
	base := filepath.Base(destPath)
	if base == "" || base == "." || base == ".." {
		return fmt.Errorf("invalid destination path %q", destPath)
	}
	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return fmt.Errorf("open output directory %s: %w", dir, err)
	}
	defer func() { _ = tree.Close() }()

	if !force {
		f, err := tree.Create(base, true, privatefs.Private)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%s already exists (use --force to overwrite)", destPath)
			}
			return fmt.Errorf("create %s: %w", destPath, err)
		}
		_, writeErr := f.Write(data)
		closeErr := f.Close()
		if writeErr != nil {
			_ = tree.Remove(base)
			return fmt.Errorf("write %s: %w", destPath, writeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close %s: %w", destPath, closeErr)
		}
		return nil
	}
	tmpFile, tmpRel, err := tree.CreateTemp("", "."+base+".*.tmp", privatefs.Private)
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", destPath, err)
	}
	renamed := false
	closed := false
	defer func() {
		if !closed {
			_ = tmpFile.Close()
		}
		if !renamed {
			_ = tree.Remove(tmpRel)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		return fmt.Errorf("write %s: %w", destPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", destPath, err)
	}
	if err := tree.RenameOpen(tmpFile, base); err != nil {
		return fmt.Errorf("replace %s: %w", destPath, err)
	}
	renamed = true
	closed = true
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close %s: %w", destPath, err)
	}
	return nil
}

// defaultDraftPullFilename is the fallback filename when an entry path yields
// no safe filename component.
const defaultDraftPullFilename = "draft.md"

// draftPullFilename derives a safe, single-component local filename from a
// draft's entry path. It handles both POSIX and Windows path forms (backslash
// separators, drive prefixes like "C:\foo\plan.md" or "C:plan.md", UNC paths
// like "\\server\share\plan.md", traversal segments, illegal characters,
// trailing dots/spaces, and Windows reserved device names like CON/NUL/COM1).
func draftPullFilename(entry string) string {
	// Normalize Windows backslashes so path splitting works identically on all OSes.
	norm := strings.ReplaceAll(entry, "\\", "/")
	// Strip trailing slashes before taking the last segment.
	norm = strings.TrimRight(norm, "/")
	if norm == "" {
		return defaultDraftPullFilename
	}
	base := path.Base(norm)
	// Strip a leading Windows drive prefix (e.g. "C:plan.md" -> "plan.md").
	if len(base) >= 2 && isASCIIAlpha(base[0]) && base[1] == ':' {
		base = base[2:]
	}
	if base == "" || base == "." || base == ".." {
		return defaultDraftPullFilename
	}

	// Replace Windows-illegal filename characters and ASCII control bytes.
	var b strings.Builder
	b.Grow(len(base))
	for i := 0; i < len(base); i++ {
		c := base[i]
		if c < 0x20 || c == 0x7f || strings.IndexByte(`<>:"/\|?*`, c) >= 0 {
			b.WriteByte('_')
		} else {
			b.WriteByte(c)
		}
	}
	clean := b.String()
	// Windows strips trailing spaces and dots; trim leading spaces too.
	clean = strings.TrimLeft(clean, " ")
	clean = strings.TrimRight(clean, " .")
	if clean == "" || clean == "." || clean == ".." {
		return defaultDraftPullFilename
	}
	// Prepend an underscore if the clean name is a Windows reserved device name.
	if isWindowsReservedDeviceName(clean) {
		clean = "_" + clean
	}
	return clean
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isWindowsReservedDeviceName reports whether name (ignoring any extension
// after the first dot, case-insensitively) is a Windows reserved device name.
func isWindowsReservedDeviceName(name string) bool {
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " ")
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}
