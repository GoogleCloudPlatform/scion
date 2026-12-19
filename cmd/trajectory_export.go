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
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/spf13/cobra"
)

type trajectoryExportFlags struct {
	runID     string
	sessionID string
	out       string
	gunzip    bool
	format    string
}

type trajectoryExportedFile struct {
	SessionID         string `json:"session_id"`
	Path              string `json:"path"`
	Bytes             int64  `json:"bytes"`
	ParserVersion     string `json:"parser_version"`
	InventorySeq      int    `json:"inventory_seq"`
	ATIFSchemaVersion string `json:"atif_schema_version"`
	FileFormat        string `json:"file_format"`
	ContentEncoding   string `json:"content_encoding"`
}

type trajectoryExportSummary struct {
	AgentID       string                   `json:"agent_id"`
	RunID         string                   `json:"run_id"`
	ParserVersion string                   `json:"parser_version,omitempty"`
	InventorySeq  int                      `json:"inventory_seq,omitempty"`
	Exported      []trajectoryExportedFile `json:"exported"`
	SkippedNoATIF []string                 `json:"skipped_no_atif,omitempty"`
}

func newTrajectoryExportCmd() *cobra.Command {
	f := &trajectoryExportFlags{}
	cmd := &cobra.Command{
		Use:   "export <agent>",
		Short: "Export converted ATIF trajectory session(s) for a run",
		Long: `Download one converted ATIF session (with --session) or all ATIF sessions
of a run (when --session is omitted) through audit-logged signed URLs.

Written files use owner-only permissions (and owner-only DACLs on Windows).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTrajectoryExport(cmd, args[0], f)
		},
	}
	cmd.Flags().StringVar(&f.runID, "run", "", "Run ID to export (required)")
	cmd.Flags().StringVar(&f.sessionID, "session", "", "Session ID to export (omit to export all ATIF sessions in the run)")
	cmd.Flags().StringVarP(&f.out, "out", "o", "", "Output file (with --session; '-' for stdout) or directory (whole run)")
	cmd.Flags().BoolVar(&f.gunzip, "gunzip", false, "Decompress gzip-encoded ATIF payloads while exporting")
	cmd.Flags().StringVar(&f.format, "format", "", "Summary output format: text or json (default text)")
	return cmd
}

func runTrajectoryExport(cmd *cobra.Command, agentRef string, f *trajectoryExportFlags) error {
	format, err := resolveTrajectoryFormat(f.format)
	if err != nil {
		return err
	}
	runID := strings.TrimSpace(f.runID)
	if runID == "" {
		return newUsageError("--run is required")
	}
	sessionID := strings.TrimSpace(f.sessionID)
	outPath := strings.TrimSpace(f.out)

	if outPath == "-" && sessionID == "" {
		return newUsageError("--out - requires --session")
	}
	if outPath == "-" && format == "json" {
		return newUsageError("--format json cannot be combined with --out -")
	}

	client, uat, err := trajectoryLoadHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(trajectoryContext(cmd), 5*time.Minute)
	defer cancel()

	agentID, err := trajectoryResolveAgentID(ctx, client, uat, strings.TrimSpace(agentRef))
	if err != nil {
		return err
	}

	if sessionID != "" {
		return exportSingleTrajectorySession(cmd, ctx, client, agentID, runID, sessionID, outPath, f.gunzip, format)
	}
	return exportWholeTrajectoryRun(cmd, ctx, client, agentID, runID, outPath, f.gunzip, format)
}

func exportSingleTrajectorySession(
	cmd *cobra.Command,
	ctx context.Context,
	client hubclient.Client,
	agentID, runID, sessionID, outPath string,
	gunzip bool,
	format string,
) error {
	dl, err := client.Trajectories().GetSessionATIFDownload(ctx, agentID, runID, sessionID, nil)
	if err != nil {
		return err
	}
	rc, err := client.Trajectories().DownloadSignedURL(ctx, dl.URL)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	if outPath == "-" {
		_, err = copyTrajectoryStream(cmd.OutOrStdout(), rc, dl.ContentEncoding, gunzip)
		return err
	}

	if outPath == "" {
		outPath = defaultATIFSessionFilename(sessionID, dl.FileFormat, dl.ContentEncoding, gunzip)
	}
	written, err := writePrivateTrajectoryFile(outPath, rc, dl.ContentEncoding, gunzip)
	if err != nil {
		return err
	}

	summary := trajectoryExportSummary{
		AgentID:       agentID,
		RunID:         runID,
		ParserVersion: dl.ParserVersion,
		InventorySeq:  dl.InventorySeq,
		Exported: []trajectoryExportedFile{{
			SessionID:         sessionID,
			Path:              outPath,
			Bytes:             written,
			ParserVersion:     dl.ParserVersion,
			InventorySeq:      dl.InventorySeq,
			ATIFSchemaVersion: dl.ATIFSchemaVersion,
			FileFormat:        dl.FileFormat,
			ContentEncoding:   effectiveExportEncoding(dl.ContentEncoding, gunzip),
		}},
	}
	return writeTrajectoryExportSummary(cmd.OutOrStdout(), summary, format)
}

func exportWholeTrajectoryRun(
	cmd *cobra.Command,
	ctx context.Context,
	client hubclient.Client,
	agentID, runID, outDir string,
	gunzip bool,
	format string,
) error {
	var (
		allSessions []telemetrycontract.TrajectorySessionSummary
		firstResp   *telemetrycontract.TrajectoryRunSessionsResponse
		cursor      string
	)
	for {
		resp, err := client.Trajectories().ListRunSessions(ctx, agentID, runID, &hubclient.TrajectoryListOptions{
			Limit:  500,
			Cursor: cursor,
		})
		if err != nil {
			return err
		}
		if firstResp == nil {
			firstResp = resp
		} else if resp.ParserVersion != firstResp.ParserVersion || resp.InventorySeq != firstResp.InventorySeq {
			return fmt.Errorf("run %s release changed mid-pagination (%s s%d -> %s s%d); retry export",
				runID, firstResp.ParserVersion, firstResp.InventorySeq, resp.ParserVersion, resp.InventorySeq)
		}
		if resp.ConversionStatus != telemetrycontract.TrajectoryConversionStatusConverted {
			if resp.FailureReason != "" {
				return fmt.Errorf("run %s is not converted (status=%s: %s)", runID, resp.ConversionStatus, sanitizeTrajectoryTerminalText(resp.FailureReason))
			}
			return fmt.Errorf("run %s is not converted (status=%s)", runID, resp.ConversionStatus)
		}
		allSessions = append(allSessions, resp.Sessions...)
		if resp.NextCursor == "" {
			break
		}
		cursor = resp.NextCursor
	}

	if outDir == "" {
		outDir = "trajectory-" + sanitizeTrajectoryFilenamePart(runID)
	}
	absOutDir, err := filepath.Abs(outDir)
	if err != nil {
		return fmt.Errorf("resolve output directory: %w", err)
	}
	tree, err := privatefs.OpenTree(absOutDir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return fmt.Errorf("open output directory %s: %w", outDir, err)
	}
	defer func() { _ = tree.Close() }()

	summary := trajectoryExportSummary{
		AgentID:       agentID,
		RunID:         runID,
		ParserVersion: firstResp.ParserVersion,
		InventorySeq:  firstResp.InventorySeq,
		Exported:      make([]trajectoryExportedFile, 0, len(allSessions)),
	}
	seq := firstResp.InventorySeq
	usedNames := make(map[string]bool)

	for _, sess := range allSessions {
		if !sess.HasATIF {
			summary.SkippedNoATIF = append(summary.SkippedNoATIF, sess.SessionID)
			continue
		}
		dl, err := client.Trajectories().GetSessionATIFDownload(ctx, agentID, runID, sess.SessionID, &hubclient.TrajectoryDownloadOptions{
			ParserVersion: firstResp.ParserVersion,
			InventorySeq:  &seq,
		})
		if err != nil {
			return fmt.Errorf("download URL for session %s: %w", sess.SessionID, err)
		}
		rc, err := client.Trajectories().DownloadSignedURL(ctx, dl.URL)
		if err != nil {
			return fmt.Errorf("download session %s: %w", sess.SessionID, err)
		}

		baseName := defaultATIFSessionFilename(sess.SessionID, dl.FileFormat, dl.ContentEncoding, gunzip)
		name := allocateUniqueTrajectoryFilename(baseName, usedNames)

		targetPath := filepath.Join(absOutDir, name)
		if _, err := pathcanon.Within(absOutDir, targetPath); err != nil {
			_ = rc.Close()
			return fmt.Errorf("output path escapes target directory: %w", err)
		}

		written, writeErr := writePrivateTrajectoryFileInTree(tree, name, rc, dl.ContentEncoding, gunzip)
		_ = rc.Close()
		if writeErr != nil {
			return fmt.Errorf("write %s: %w", targetPath, writeErr)
		}

		summary.Exported = append(summary.Exported, trajectoryExportedFile{
			SessionID:         sess.SessionID,
			Path:              filepath.Join(outDir, name),
			Bytes:             written,
			ParserVersion:     dl.ParserVersion,
			InventorySeq:      dl.InventorySeq,
			ATIFSchemaVersion: dl.ATIFSchemaVersion,
			FileFormat:        dl.FileFormat,
			ContentEncoding:   effectiveExportEncoding(dl.ContentEncoding, gunzip),
		})
	}

	return writeTrajectoryExportSummary(cmd.OutOrStdout(), summary, format)
}

func allocateUniqueTrajectoryFilename(baseName string, used map[string]bool) string {
	// Key by lowercase so names that differ only in case (e.g. "abc" vs "ABC")
	// cannot clobber each other on case-insensitive filesystems (Windows/macOS).
	key := strings.ToLower(baseName)
	if !used[key] {
		used[key] = true
		return baseName
	}
	stem, rest, hasATIF := strings.Cut(baseName, ".atif.")
	for n := 2; ; n++ {
		var candidate string
		if hasATIF {
			candidate = fmt.Sprintf("%s-%d.atif.%s", stem, n, rest)
		} else {
			ext := filepath.Ext(baseName)
			candidate = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(baseName, ext), n, ext)
		}
		candKey := strings.ToLower(candidate)
		if !used[candKey] {
			used[candKey] = true
			return candidate
		}
	}
}

func defaultATIFSessionFilename(sessionID, fileFormat, contentEncoding string, gunzip bool) string {
	// file_format is server-supplied and untrusted: NormalizeATIFFileFormat
	// enforces the closed allowlist ("json", "jsonl") with "json" fallback so
	// the extension can never escape the target directory.
	ext := telemetrycontract.NormalizeATIFFileFormat(fileFormat)
	if !gunzip && contentEncoding == telemetrycontract.TrajectoryContentEncodingGzip {
		ext += ".gz"
	}
	return sanitizeTrajectoryFilenamePart(sessionID) + ".atif." + ext
}

func effectiveExportEncoding(contentEncoding string, gunzip bool) string {
	if gunzip && contentEncoding == telemetrycontract.TrajectoryContentEncodingGzip {
		return "identity"
	}
	return contentEncoding
}

func writePrivateTrajectoryFile(outPath string, src io.Reader, contentEncoding string, gunzip bool) (int64, error) {
	absPath, err := filepath.Abs(outPath)
	if err != nil {
		return 0, fmt.Errorf("resolve output path: %w", err)
	}
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)
	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return 0, fmt.Errorf("open output directory: %w", err)
	}
	defer func() { _ = tree.Close() }()

	return writePrivateTrajectoryFileInTree(tree, base, src, contentEncoding, gunzip)
}

// writePrivateTrajectoryFileInTree streams src into a private temporary file
// inside tree and atomically renames the open handle onto targetName via
// RenameOpen so overwriting an existing longer file never leaves stale
// trailing bytes and a swapped temp path cannot land at the target.
func writePrivateTrajectoryFileInTree(tree *privatefs.Tree, targetName string, src io.Reader, contentEncoding string, gunzip bool) (int64, error) {
	tmpFile, tmpRel, err := tree.CreateTemp("", ".trajectory-export-*.tmp", privatefs.Private)
	if err != nil {
		return 0, fmt.Errorf("create temp file: %w", err)
	}
	cleanup := func() {
		_ = tmpFile.Close()
		_ = tree.Remove(tmpRel)
	}
	written, copyErr := copyTrajectoryStream(tmpFile, src, contentEncoding, gunzip)
	if copyErr != nil {
		cleanup()
		return 0, copyErr
	}
	if err := tree.RenameOpen(tmpFile, targetName); err != nil {
		cleanup()
		return 0, fmt.Errorf("rename temp file to %s: %w", targetName, err)
	}
	if err := tmpFile.Close(); err != nil {
		return 0, fmt.Errorf("close %s: %w", targetName, err)
	}
	return written, nil
}

func copyTrajectoryStream(dst io.Writer, src io.Reader, contentEncoding string, gunzip bool) (int64, error) {
	if gunzip && contentEncoding == telemetrycontract.TrajectoryContentEncodingGzip {
		gz, err := gzip.NewReader(src)
		if err != nil {
			return 0, fmt.Errorf("decompress ATIF gzip stream: %w", err)
		}
		defer func() { _ = gz.Close() }()
		return io.Copy(dst, gz)
	}
	return io.Copy(dst, src)
}

func writeTrajectoryExportSummary(w io.Writer, summary trajectoryExportSummary, format string) error {
	if format == "json" {
		return writeTrajectoryJSON(w, summary)
	}
	for _, f := range summary.Exported {
		_, _ = fmt.Fprintf(w, "Exported session %s -> %s (%s)\n",
			sanitizeTrajectoryTerminalText(f.SessionID),
			sanitizeTrajectoryTerminalText(f.Path),
			formatTrajectoryBytes(f.Bytes))
	}
	if len(summary.SkippedNoATIF) > 0 {
		_, _ = fmt.Fprintf(w, "Skipped %d zero-step session(s) without ATIF.\n", len(summary.SkippedNoATIF))
	}
	if len(summary.Exported) == 0 {
		_, _ = fmt.Fprintln(w, "No ATIF sessions exported.")
	}
	return nil
}
