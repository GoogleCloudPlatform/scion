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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/GoogleCloudPlatform/scion/pkg/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

var (
	buildPackListScope  string
	buildPackListKind   string
	buildPackListLimit  int
	buildPackListCursor string

	buildPackGetScope string
	buildPackGetDest  string
)

var artifactBuildPackCmd = &cobra.Command{
	Use:   "build-pack",
	Short: "List and fetch HTML artifact build packs",
	Long: `Discover and materialize versioned HTML artifact build packs from the Hub-wide
or current project-private catalog.

Admin catalog operations (validate, install, retire, export) are reserved for
the Web UI. Authors must always pass --scope hub|project explicitly so a
project pack cannot silently shadow a Hub pack of the same ID and version.

Commands:
  scion artifact build-pack list [--scope hub|project] [--kind html|review|app]
  scion artifact build-pack get <id>@<version> --scope hub|project --dest <new-dir>`,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 || args[0] == "help" {
			return pflag.ErrHelp
		}
		return cobra.NoArgs(cmd, args)
	},
	Run: func(cmd *cobra.Command, args []string) {},
}

var artifactBuildPackListCmd = &cobra.Command{
	Use:   "list",
	Short: "List active HTML artifact build packs",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		settings, client, _, err := requireArtifactHubClient()
		if err != nil {
			return err
		}
		projectID := resolveBuildPackProjectID(settings)
		if projectID == "" {
			return errors.New("could not resolve current project UUID; pass --project or run inside a project")
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return listArtifactBuildPacks(ctx, client.Artifacts(), cmd.OutOrStdout(), projectID, &hubclient.ListArtifactBuildPacksOptions{
			Scope:  strings.TrimSpace(buildPackListScope),
			Kind:   strings.TrimSpace(buildPackListKind),
			Limit:  buildPackListLimit,
			Cursor: strings.TrimSpace(buildPackListCursor),
		}, isJSONOutput())
	},
}

var artifactBuildPackGetCmd = &cobra.Command{
	Use:   "get <id>@<version>",
	Short: "Download and materialize a build pack's source/ into a new directory",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		settings, client, _, err := requireArtifactHubClient()
		if err != nil {
			return err
		}
		projectID := resolveBuildPackProjectID(settings)
		if projectID == "" {
			return errors.New("could not resolve current project UUID; pass --project or run inside a project")
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
		defer cancel()
		return getArtifactBuildPack(ctx, client.Artifacts(), cmd.OutOrStdout(), projectID, args[0], buildPackGetScope, buildPackGetDest, isJSONOutput())
	},
}

func init() {
	artifactBuildPackListCmd.Flags().StringVar(&buildPackListScope, "scope", "", "Filter by catalog scope: hub or project")
	artifactBuildPackListCmd.Flags().StringVar(&buildPackListKind, "kind", "", "Filter by pack kind: html, review, or app")
	artifactBuildPackListCmd.Flags().IntVar(&buildPackListLimit, "limit", 0, "Maximum packs per page (default 25, max 100)")
	artifactBuildPackListCmd.Flags().StringVar(&buildPackListCursor, "cursor", "", "Pagination cursor from a previous list call")

	artifactBuildPackGetCmd.Flags().StringVar(&buildPackGetScope, "scope", "", "Catalog scope to fetch from: hub or project (required)")
	artifactBuildPackGetCmd.Flags().StringVar(&buildPackGetDest, "dest", "", "New destination directory for materialized source/ files (required)")

	artifactBuildPackCmd.AddCommand(artifactBuildPackListCmd, artifactBuildPackGetCmd)
	artifactCmd.AddCommand(artifactBuildPackCmd)
}

func resolveBuildPackProjectID(settings interface{ GetHubProjectID() string }) string {
	if settings != nil {
		if id := strings.TrimSpace(settings.GetHubProjectID()); id != "" {
			return id
		}
	}
	return strings.TrimSpace(projectkeys.ProjectIDFromEnv(os.Getenv))
}

func parsePackPin(arg string) (string, string, error) {
	id, ver, ok := strings.Cut(strings.TrimSpace(arg), "@")
	if !ok || id == "" || ver == "" {
		return "", "", fmt.Errorf("pack reference %q must be in <id>@<version> format", arg)
	}
	if !artifactpacks.ValidID(id) {
		return "", "", fmt.Errorf("invalid pack ID %q", id)
	}
	if _, err := artifactpacks.ParseVersion(ver); err != nil {
		return "", "", fmt.Errorf("invalid pack version %q: %w", ver, err)
	}
	return id, ver, nil
}

func listArtifactBuildPacks(ctx context.Context, svc hubclient.ArtifactService, out io.Writer, projectID string, opts *hubclient.ListArtifactBuildPacksOptions, asJSON bool) error {
	if opts != nil && opts.Scope != "" && opts.Scope != "hub" && opts.Scope != "project" {
		return fmt.Errorf("--scope must be \"hub\" or \"project\"")
	}
	if opts != nil && opts.Kind != "" && !artifactpacks.Kind(opts.Kind).Valid() {
		return fmt.Errorf("--kind must be \"html\", \"review\", or \"app\"")
	}

	res, err := svc.ListBuildPacks(ctx, projectID, opts)
	if err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	if len(res.Packs) == 0 {
		_, _ = fmt.Fprintln(out, "No active artifact build packs found.")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SCOPE\tPROJECT\tID\tVERSION\tKIND\tENTRY\tDIGEST\tTITLE")
	for _, p := range res.Packs {
		projCol := "-"
		if p.ProjectID != "" {
			projCol = p.ProjectID
		}
		shortDigest := p.Digest
		if len(shortDigest) > 12 {
			shortDigest = shortDigest[:12]
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			p.Scope, projCol, p.ID, p.Version, p.Kind, p.Entry, shortDigest, p.Title)
	}
	_ = tw.Flush()
	if res.NextCursor != "" {
		_, _ = fmt.Fprintf(out, "\nNext cursor: %s\n", res.NextCursor)
	}
	return nil
}

func getArtifactBuildPack(ctx context.Context, svc hubclient.ArtifactService, out io.Writer, projectID, pinArg, scope, destDir string, asJSON bool) error {
	packID, version, err := parsePackPin(pinArg)
	if err != nil {
		return err
	}
	scope = strings.TrimSpace(scope)
	if scope != "hub" && scope != "project" {
		return errors.New("--scope is required and must be \"hub\" or \"project\"")
	}
	destDir = strings.TrimSpace(destDir)
	if destDir == "" {
		return errors.New("--dest is required and must name a new directory")
	}

	raw, headerDigest, err := svc.DownloadBuildPackSource(ctx, projectID, scope, packID, version)
	if err != nil {
		return err
	}

	// Revalidate the downloaded archive completely in memory before writing any bytes.
	parsed, err := artifactpacks.ReadArchive(raw)
	if err != nil {
		return fmt.Errorf("downloaded build pack failed validation: %w", err)
	}
	if parsed.Manifest.ID != packID || parsed.Manifest.Version != version {
		return fmt.Errorf("downloaded pack identity %s@%s does not match requested %s@%s",
			parsed.Manifest.ID, parsed.Manifest.Version, packID, version)
	}
	if headerDigest != "" && parsed.Digest != headerDigest {
		return fmt.Errorf("downloaded pack digest %s does not match server header %s", parsed.Digest, headerDigest)
	}

	// Materialize into private sibling temp dir and publish exclusively (no-replace).
	if err := artifactpacks.MaterializeSource(parsed, destDir); err != nil {
		return err
	}

	result := map[string]any{
		"scope":   scope,
		"id":      parsed.Manifest.ID,
		"version": parsed.Manifest.Version,
		"kind":    parsed.Manifest.Kind,
		"entry":   parsed.Manifest.Entry,
		"digest":  parsed.Digest,
		"dest":    destDir,
	}
	if scope == "project" {
		result["projectId"] = projectID
	}

	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}

	if scope == "project" {
		_, _ = fmt.Fprintf(out, "Materialized %s@%s (scope=project, project=%s)\n", parsed.Manifest.ID, parsed.Manifest.Version, projectID)
	} else {
		_, _ = fmt.Fprintf(out, "Materialized %s@%s (scope=hub)\n", parsed.Manifest.ID, parsed.Manifest.Version)
	}
	_, _ = fmt.Fprintf(out, "Digest: %s\n", parsed.Digest)
	_, _ = fmt.Fprintf(out, "Destination: %s\n", destDir)
	return nil
}
