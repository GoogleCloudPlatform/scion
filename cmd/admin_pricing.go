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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/spf13/cobra"
)

// adminPricingRequestTimeout is the per-RPC timeout for Hub pricing admin API
// calls. Each Hub call receives its own fresh timeout context so interactive
// confirmation time never consumes the apply request deadline. Injectable for
// tests.
var adminPricingRequestTimeout = 60 * time.Second

var pricingAdminClientLoader = func() (hubclient.PricingService, error) {
	_, client, err := loadHubClient()
	if err != nil {
		return nil, err
	}
	return client.Pricing(), nil
}

var (
	adminPricingExportOutput        string
	adminPricingImportDryRun        bool
	adminPricingImportYes           bool
	adminPricingImportUseCurrentRev bool
)

var adminPricingCmd = &cobra.Command{
	Use:   "pricing",
	Short: "Export and import Hub pricing configuration",
	Long: `Administrative operations for exporting and importing the Hub's
operator pricing overrides and model aliases in the portable v1 JSON format.

These commands talk to the running Scion Hub over its administrative API and
require a Hub administrator identity with hub.config.read / hub.config.update
permissions. Changes apply prospectively to usage recorded after import.`,
}

var adminPricingExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Export Hub pricing overrides and aliases to JSON",
	Long: `Export the Hub's stored pricing overrides and model aliases as a
portable scion.pricing-config v1 JSON document.

Exports succeed even when the stored configuration is currently invalid so
operators can inspect, fix, and re-import it. A warning is printed to stderr
when the exported configuration is invalid.`,
	Args: cobra.NoArgs,
	RunE: runAdminPricingExport,
}

var adminPricingImportCmd = &cobra.Command{
	Use:   "import <file>",
	Short: "Validate and replace Hub pricing overrides and aliases from JSON",
	Long: `Import a portable scion.pricing-config v1 JSON document, replacing
the Hub's entire operator override and alias set atomically.

When the input file carries source.hub_revision (from an earlier export), that
revision is used as If-Match so concurrent edits on the Hub are detected
instead of silently overwritten (pass --use-current-revision to overwrite the
Hub's current revision instead). Externally authored files without source fetch
the current Hub revision for If-Match.

The command runs a server-side dry run to print the diff and asks for
confirmation before writing unless --yes is set. Pass "-" as <file> to read
from stdin (requires --yes or --dry-run).`,
	Args: cobra.ExactArgs(1),
	RunE: runAdminPricingImport,
}

func init() {
	adminPricingExportCmd.Flags().StringVarP(&adminPricingExportOutput, "output", "o", "", "Write exported JSON to file instead of stdout")

	adminPricingImportCmd.Flags().BoolVar(&adminPricingImportDryRun, "dry-run", false, "Validate and print diff without applying changes")
	adminPricingImportCmd.Flags().BoolVarP(&adminPricingImportYes, "yes", "y", false, "Skip interactive confirmation prompt")
	adminPricingImportCmd.Flags().BoolVar(&adminPricingImportUseCurrentRev, "use-current-revision", false, "Use the Hub's current config revision for If-Match instead of source.hub_revision from the file")

	adminPricingCmd.AddCommand(adminPricingExportCmd)
	adminPricingCmd.AddCommand(adminPricingImportCmd)
	adminCmd.AddCommand(adminPricingCmd)
}

func newAdminPricingCallContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, adminPricingRequestTimeout)
}

func runAdminPricingExport(cmd *cobra.Command, _ []string) error {
	svc, err := pricingAdminClientLoader()
	if err != nil {
		return err
	}

	ctx, cancel := newAdminPricingCallContext(cmd)
	defer cancel()

	res, err := svc.ExportConfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to export pricing configuration: %w", err)
	}

	var pretty bytes.Buffer
	if err := json.Indent(&pretty, res.Raw, "", "  "); err != nil {
		enc := json.NewEncoder(&pretty)
		enc.SetIndent("", "  ")
		if encErr := enc.Encode(res.Document); encErr != nil {
			return fmt.Errorf("format exported pricing configuration: %w", encErr)
		}
	} else {
		pretty.WriteByte('\n')
	}

	if !res.ConfigValid {
		errMsg := "stored pricing configuration is currently invalid"
		if res.Document != nil && res.Document.Source != nil && res.Document.Source.ConfigError != "" {
			errMsg += fmt.Sprintf(": %q", res.Document.Source.ConfigError)
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", errMsg)
	}

	outPath := strings.TrimSpace(adminPricingExportOutput)
	if outPath == "" || outPath == "-" {
		_, err = cmd.OutOrStdout().Write(pretty.Bytes())
		return err
	}

	if err := writePrivatePricingFile(outPath, pretty.Bytes()); err != nil {
		return fmt.Errorf("write export file %q: %w", outPath, err)
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Exported pricing configuration to %s (ETag: %s)\n", outPath, res.ETag)
	return nil
}

func writePrivatePricingFile(path string, data []byte) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)
	tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return err
	}
	defer func() { _ = tree.Close() }()
	return tree.WriteFile(base, data, privatefs.Private)
}

func extractSourceHubRevision(raw []byte) (int64, bool) {
	var env struct {
		Source *struct {
			HubRevision *int64 `json:"hub_revision"`
		} `json:"source"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0, false
	}
	if env.Source == nil || env.Source.HubRevision == nil || *env.Source.HubRevision < 0 {
		return 0, false
	}
	return *env.Source.HubRevision, true
}

func runAdminPricingImport(cmd *cobra.Command, args []string) error {
	filePath := strings.TrimSpace(args[0])
	if filePath == "-" && !adminPricingImportDryRun && !adminPricingImportYes {
		return newUsageError("reading from stdin ('-') requires --yes or --dry-run")
	}

	raw, err := readBoundedPricingFile(filePath, cmd.InOrStdin())
	if err != nil {
		return err
	}

	svc, err := pricingAdminClientLoader()
	if err != nil {
		return err
	}

	// Determine If-Match ETag: prefer source.hub_revision when present in the
	// file unless --use-current-revision is explicitly set.
	var etag string
	usedFileRevision := false
	fileRevision, hasFileRevision := extractSourceHubRevision(raw)
	if hasFileRevision && !adminPricingImportUseCurrentRev {
		etag = fmt.Sprintf(`"rev-%d"`, fileRevision)
		usedFileRevision = true
	} else {
		expCtx, expCancel := newAdminPricingCallContext(cmd)
		exported, expErr := svc.ExportConfig(expCtx)
		expCancel()
		if expErr != nil {
			return fmt.Errorf("failed to fetch current pricing configuration revision: %w", expErr)
		}
		etag = strings.TrimSpace(exported.ETag)
		if etag == "" && exported.Document != nil && exported.Document.Source != nil {
			etag = fmt.Sprintf(`"rev-%d"`, exported.Document.Source.HubRevision)
		}
		if etag == "" {
			return errors.New("hub export response did not include a config revision ETag")
		}
	}

	// Always run dry-run first with its own fresh timeout context.
	dryCtx, dryCancel := newAdminPricingCallContext(cmd)
	dryResp, err := svc.ImportConfig(dryCtx, raw, hubclient.PricingImportOptions{
		IfMatch: etag,
		DryRun:  true,
	})
	dryCancel()
	if err != nil {
		return renderPricingImportError(cmd.ErrOrStderr(), err, usedFileRevision, fileRevision)
	}

	renderPricingImportDiff(cmd.OutOrStdout(), dryResp)

	if adminPricingImportDryRun {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Dry run complete; no changes were written.")
		return nil
	}

	if !adminPricingImportYes {
		_, _ = fmt.Fprint(cmd.OutOrStdout(), "Apply pricing configuration? [y/N]: ")
		reader := bufio.NewReader(cmd.InOrStdin())
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("read confirmation: %w", readErr)
		}
		answer := strings.ToLower(strings.TrimSpace(line))
		if answer != "y" && answer != "yes" {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Import cancelled; no changes were written.")
			return nil
		}
	}

	// Derive a fresh timeout context after confirmation so reading the diff
	// never exhausts the apply request deadline.
	applyCtx, applyCancel := newAdminPricingCallContext(cmd)
	defer applyCancel()
	applyResp, err := svc.ImportConfig(applyCtx, raw, hubclient.PricingImportOptions{
		IfMatch: etag,
		DryRun:  false,
	})
	if err != nil {
		return renderPricingImportError(cmd.ErrOrStderr(), err, usedFileRevision, fileRevision)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Imported pricing configuration (revision %d -> %d). Changes apply prospectively to usage recorded after this import.\n",
		applyResp.PreviousRevision, applyResp.PricingRevision,
	)
	return nil
}

func readBoundedPricingFile(path string, stdin io.Reader) ([]byte, error) {
	var r io.Reader
	if path == "-" {
		r = stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open pricing config file %q: %w", path, err)
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, pricing.MaxConfigDocumentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read pricing config file %q: %w", path, err)
	}
	if len(data) > pricing.MaxConfigDocumentBytes {
		return nil, fmt.Errorf("pricing config file %q exceeds maximum size of %d bytes", path, pricing.MaxConfigDocumentBytes)
	}
	return data, nil
}

func renderPricingImportError(errOut io.Writer, err error, usedFileRevision bool, fileRevision int64) error {
	var valErr *hubclient.PricingImportValidationError
	if errors.As(err, &valErr) && len(valErr.Problems) > 0 {
		_, _ = fmt.Fprintf(errOut, "Pricing configuration validation failed (%d problem(s)):\n", len(valErr.Problems))
		for _, p := range valErr.Problems {
			if p.Location == "" {
				_, _ = fmt.Fprintf(errOut, "  (document): %q\n", p.Message)
			} else {
				_, _ = fmt.Fprintf(errOut, "  %q: %q\n", p.Location, p.Message)
			}
		}
		return fmt.Errorf("pricing configuration validation failed (%d problem(s))", len(valErr.Problems))
	}
	var apiErr *apiclient.APIError
	if usedFileRevision && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusPreconditionFailed {
		return fmt.Errorf("pricing configuration changed on the Hub since this file was exported (file hub_revision=%d); re-export and merge, or pass --use-current-revision to overwrite the current revision", fileRevision)
	}
	return fmt.Errorf("failed to import pricing configuration: %w", err)
}

func renderPricingImportDiff(out io.Writer, resp *hubclient.PricingImportResponse) {
	_, _ = fmt.Fprintf(out, "Pricing configuration diff (base revision %d):\n", resp.PreviousRevision)
	renderPricingDiffSection(out, "Overrides", resp.Diff.Overrides)
	renderPricingDiffSection(out, "Aliases", resp.Diff.Aliases)
}

func renderPricingDiffSection(out io.Writer, label string, sec hubclient.PricingImportDiffSection) {
	_, _ = fmt.Fprintf(out, "  %s: +%d added, ~%d changed, -%d removed, %d unchanged\n",
		label, sec.Added, sec.Changed, sec.Removed, sec.Unchanged)

	zeroRateSet := make(map[string]struct{}, len(sec.ZeroRateKeys))
	for _, k := range sec.ZeroRateKeys {
		zeroRateSet[k] = struct{}{}
	}
	addedByKey := make(map[string][]hubclient.PricingImportAddedField, len(sec.AddedDetails))
	for _, d := range sec.AddedDetails {
		addedByKey[d.Key] = d.Fields
	}
	detailsByKey := make(map[string][]hubclient.PricingImportFieldChange, len(sec.ChangedDetails))
	for _, d := range sec.ChangedDetails {
		detailsByKey[d.Key] = d.Changes
	}

	for _, k := range sec.AddedKeys {
		if _, isZero := zeroRateSet[k]; isZero {
			_, _ = fmt.Fprintf(out, "    + %q [WARNING: rate set to 0]\n", k)
		} else {
			_, _ = fmt.Fprintf(out, "    + %q\n", k)
		}
		for _, f := range addedByKey[k] {
			if f.ZeroRate {
				_, _ = fmt.Fprintf(out, "      %s: %q [WARNING: rate set to 0]\n", f.Field, f.Value)
			} else {
				_, _ = fmt.Fprintf(out, "      %s: %q\n", f.Field, f.Value)
			}
		}
	}
	for _, k := range sec.ChangedKeys {
		_, _ = fmt.Fprintf(out, "    ~ %q\n", k)
		for _, ch := range detailsByKey[k] {
			if ch.ZeroRate {
				_, _ = fmt.Fprintf(out, "      %s: %q -> %q [WARNING: rate set to 0]\n", ch.Field, ch.Old, ch.New)
			} else {
				_, _ = fmt.Fprintf(out, "      %s: %q -> %q\n", ch.Field, ch.Old, ch.New)
			}
		}
	}
	for _, k := range sec.RemovedKeys {
		_, _ = fmt.Fprintf(out, "    - %q\n", k)
	}
}
