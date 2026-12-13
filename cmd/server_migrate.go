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
	"log/slog"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/internal/writesonread"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
	"github.com/GoogleCloudPlatform/scion/pkg/servermigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/spf13/cobra"
)

const migrateSchemaShadowCheckName = "database.schema_shadowing"

var (
	migrateFrom               string
	migrateTo                 string
	migrateDropSource         bool
	migrateKeepSource         bool
	migrateBatchSize          int
	migrateIgnoreSourceTables []string
	migrateSourceRunningOK    bool
	migratePreflight          bool
	migratePreflightOnly      bool
	migrateHosted             bool
)

// Test seams for read-only PostgreSQL preflight checks in server migrate.
var (
	openMigratePreflightPostgres = func(dsn string) (*ent.Client, error) {
		return entc.OpenPostgresReadOnly(dsn, preflightPostgresPool())
	}
	checkMigrateSchemaShadowing = entadapter.CheckSchemaShadowing
)

// serverMigrateCmd copies all Hub state (Ent node tables, M2M join tables,
// webchat_* and artifact* tables) from a read-only SQLite database into an
// empty PostgreSQL database in a single transaction, resets sequences, and
// verifies per-table row counts before committing.
var serverMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Migrate Hub data from SQLite to PostgreSQL",
	Long: `Copy all Hub state (Ent entities, M2M join tables, webchat_* and artifact*
tables) from a SQLite database into an empty PostgreSQL database.

The migration is:
  - Dependency-ordered: parents are inserted before children so every foreign
    key resolves at insert time.
  - Atomic: all data copies, sequence resets, and row-count verifications run
    inside a single PostgreSQL transaction. Any failure rolls back cleanly,
    leaving target data tables empty so re-running is safe.
  - Empty-target only: refuses if any non-ledger table on the destination
    already contains rows.
  - Read-only on the source: the SQLite file is opened with PRAGMA query_only
    and read in a single snapshot transaction. The source Hub must be stopped
    first (checked via hub_instances; override with --source-running-ok).
  - Verified: PostgreSQL sequences are reset and source/destination COUNT(*)
    totals are compared for every copied table before commit.
  - Guarded: like server start, it refuses to create the destination tables
    when the first schema on the destination's search_path has no Hub tables
    but a later schema does. Set server.database.allow_shadowed_schema: true
    (SCION_SERVER_DATABASE_ALLOWSHADOWEDSCHEMA=true) to proceed anyway.

By default the source SQLite file is left untouched (--keep-source). Pass
--drop-source for an explicit cutover that deletes the SQLite file after a
successful, verified migration.

Examples:
  # Dry-run target settings.yaml and PostgreSQL search_path before stopping the live Hub.
  scion server migrate --preflight-only \
    --to "postgres://scion:secret@db.example.com:5432/scion?sslmode=require" \
    --config ~/.scion/settings.yaml \
    --hosted

  # Copy into an empty PostgreSQL database; leaves SQLite in place.
  scion server migrate \
    --from sqlite:///var/lib/scion/hub.db \
    --to "postgres://scion:secret@db.example.com:5432/scion?sslmode=require"

  # Emit the per-table report as JSON for automation.
  scion server migrate --json \
    --from sqlite:///var/lib/scion/hub.db \
    --to "postgres://scion:secret@db.example.com:5432/scion?sslmode=require"

  # Explicit cutover: delete the SQLite file once migration succeeds.
  scion server migrate \
    --from sqlite:///var/lib/scion/hub.db \
    --to "postgres://scion:secret@db:5432/scion?sslmode=require" \
    --drop-source`,
	RunE: runServerMigrate,
}

func init() {
	serverCmd.AddCommand(serverMigrateCmd)

	serverMigrateCmd.Flags().StringVar(&migrateFrom, "from", "", "Source SQLite DSN (e.g. sqlite:///path/to/hub.db) [required unless --preflight-only]")
	serverMigrateCmd.Flags().StringVar(&migrateTo, "to", "", "Destination PostgreSQL DSN (e.g. postgres://user:pass@host:5432/db?sslmode=require) [required]")
	serverMigrateCmd.Flags().BoolVar(&migrateKeepSource, "keep-source", true, "Leave the source SQLite file untouched (default)")
	serverMigrateCmd.Flags().BoolVar(&migrateDropSource, "drop-source", false, "Delete the source SQLite file after a successful migration (explicit cutover)")
	serverMigrateCmd.Flags().IntVar(&migrateBatchSize, "batch-size", 0, "Max rows per bulk insert statement (0 = default, clamped per table)")
	serverMigrateCmd.Flags().StringArrayVar(&migrateIgnoreSourceTables, "ignore-source-table", nil, "Acknowledge and skip an unclassified table in the source SQLite database (repeatable)")
	serverMigrateCmd.Flags().BoolVar(&migrateSourceRunningOK, "source-running-ok", false, "Allow migrating even if hub_instances shows a live source Hub heartbeat")
	serverMigrateCmd.Flags().StringVarP(&serverConfigPath, "config", "c", "", "Path to server configuration file")
	serverMigrateCmd.Flags().BoolVar(&migratePreflight, "preflight", false, "Validate target Hub startup configuration before copying data (enabled automatically when --config is set)")
	serverMigrateCmd.Flags().BoolVar(&migratePreflightOnly, "preflight-only", false, "Dry-run target startup-config validation and PostgreSQL connectivity/search_path checks without copying data")
	serverMigrateCmd.Flags().BoolVar(&migrateHosted, "hosted", false, "Validate target startup config as a hosted deployment (overrides server.mode / SCION_SERVER_MODE)")

	_ = serverMigrateCmd.MarkFlagRequired("to")
}

func runServerMigrate(cmd *cobra.Command, _ []string) error {
	pinProcessUTC()

	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	statusOut := out
	if isJSONOutput() {
		statusOut = cmd.ErrOrStderr()
	}

	if migratePreflightOnly {
		writesonread.Set()
	}

	if migrateBatchSize < 0 {
		return newUsageError("batch size must be non-negative, got %d", migrateBatchSize)
	}

	var srcDSN, srcPath string
	var err error
	if !migratePreflightOnly || migrateFrom != "" {
		srcDSN, srcPath, err = parseSQLiteSourceDSN(migrateFrom)
		if err != nil {
			return err
		}
	}
	dstDSN, err := parsePostgresDestDSN(migrateTo)
	if err != nil {
		return err
	}

	cfg, err := config.LoadGlobalConfig(serverConfigPath)
	if err != nil {
		return fmt.Errorf("loading server config: %w", err)
	}

	runPreflight := migratePreflightOnly || migratePreflight || (!cmd.Flags().Changed("preflight") && serverConfigPath != "")
	if runPreflight {
		hosted := resolvePreflightHostedMode(migrateHosted, cmd.Flags().Changed("hosted"), cfg)
		if migratePreflightOnly {
			return runServerMigratePreflightOnly(ctx, cfg, dstDSN, hosted, out, isJSONOutput())
		}
		rep := buildMigratePreflightReport([]string{serverStartupConfigCheckName}, migrateTargetStartupFindings(cfg, dstDSN, hosted))
		if rep.Blocking > 0 {
			if isJSONOutput() {
				return writePreflightReport(out, rep, "json")
			}
			return writePreflightReport(statusOut, rep, "")
		}
		if rep.Warnings > 0 {
			_ = writePreflightText(statusOut, rep)
		}
	}

	allowShadowed := cfg.Database.AllowShadowedSchema
	relayRole := cfg.Database.RelayRole

	_, _ = fmt.Fprintf(statusOut, "Opening source (read-only): %s\n", srcPath)
	src, err := entc.OpenSQLiteReadOnly(srcDSN)
	if err != nil {
		return fmt.Errorf("opening source sqlite: %w", err)
	}
	defer func() {
		if src != nil {
			_ = src.Close()
		}
	}()

	_, _ = fmt.Fprintln(statusOut, "Opening destination PostgreSQL")
	dst, err := entc.OpenPostgres(dstDSN, entc.PoolConfig{MaxOpenConns: 10, MaxIdleConns: 5})
	if err != nil {
		return fmt.Errorf("opening destination postgres: %w", err)
	}
	defer func() { _ = dst.Close() }()

	_, _ = fmt.Fprintln(statusOut, "Ensuring destination schema (auto-migrate)")
	if err := migrateHubSchema(ctx, dst, allowShadowed, true); err != nil {
		return fmt.Errorf("destination: %w", err)
	}
	if err := entadapter.EnsureRelayRoleGrants(ctx, dst, relayRole, nil); err != nil {
		return fmt.Errorf("destination relay role grants: %w", err)
	}

	opts := buildServerMigrateOptions(statusOut)
	if err := executeServerMigrate(ctx, out, statusOut, isJSONOutput(), opts, func(ctx context.Context, o servermigrate.Options) (*servermigrate.Report, error) {
		return servermigrate.Run(ctx, src, dst, o)
	}); err != nil {
		return err
	}

	if migrateDropSource {
		_ = src.Close()
		src = nil
		_, _ = fmt.Fprintf(statusOut, "Dropping source SQLite file: %s\n", srcPath)
		if err := dropSQLiteFile(srcPath); err != nil {
			return fmt.Errorf("dropping source: %w", err)
		}
		_, _ = fmt.Fprintln(statusOut, "Source dropped.")
	} else {
		_, _ = fmt.Fprintf(statusOut, "Source left in place: %s\n", srcPath)
	}

	return nil
}

// migrateTargetStartupFindings validates cfg as a target PostgreSQL Hub config
// using dstDSN without mutating cfg.
func migrateTargetStartupFindings(cfg *config.GlobalConfig, dstDSN string, hosted bool) []preflight.Finding {
	targetCfg := *cfg
	targetCfg.Database.Driver = "postgres"
	targetCfg.Database.URL = dstDSN
	return validateStartupConfigForPreflight(&targetCfg, hosted)
}

// runServerMigratePreflightOnly validates target startup configuration and
// runs a read-only PostgreSQL connectivity + search_path shadow check without
// creating tables, copying data, or writing files.
func runServerMigratePreflightOnly(ctx context.Context, cfg *config.GlobalConfig, dstDSN string, hosted bool, out io.Writer, jsonOut bool) error {
	findings := migrateTargetStartupFindings(cfg, dstDSN, hosted)

	dst, err := openMigratePreflightPostgres(dstDSN)
	if err != nil {
		return fmt.Errorf("opening destination postgres read only: %s", config.RedactDSNIn(err.Error(), "postgres", dstDSN))
	}
	defer func() {
		if dst != nil {
			_ = dst.Close()
		}
	}()

	if err := checkMigrateSchemaShadowing(ctx, dst, cfg.Database.AllowShadowedSchema, slog.Default()); err != nil {
		var shadow *entadapter.SchemaShadowError
		if errors.As(err, &shadow) {
			findings = append(findings, preflight.Finding{
				Check:         migrateSchemaShadowCheckName,
				Code:          migrateSchemaShadowCheckName + ".shadowed",
				Severity:      preflight.SeverityBlock,
				Message:       fmt.Sprintf("PostgreSQL schema %q, which has no hub tables, is ahead of schema %q on the search_path", shadow.CurrentSchema, shadow.ShadowedSchema),
				Remediation:   "fix the PostgreSQL search_path or set server.database.allow_shadowed_schema: true",
				BlocksStartup: true,
			})
		} else {
			return fmt.Errorf("checking the PostgreSQL search_path: %s", config.RedactDSNIn(err.Error(), "postgres", dstDSN))
		}
	}

	rep := buildMigratePreflightReport([]string{migrateSchemaShadowCheckName, serverStartupConfigCheckName}, findings)
	format := ""
	if jsonOut {
		format = "json"
	}
	return writePreflightReport(out, rep, format)
}

func buildMigratePreflightReport(checks []string, findings []preflight.Finding) preflight.Report {
	if findings == nil {
		findings = []preflight.Finding{}
	}
	rep := preflight.Report{
		Version:  preflight.ReportVersion,
		Checks:   checks,
		Findings: findings,
	}
	for _, f := range findings {
		switch f.Severity {
		case preflight.SeverityBlock:
			rep.Blocking++
		case preflight.SeverityWarn:
			rep.Warnings++
		}
	}
	return rep
}

func buildServerMigrateOptions(statusOut io.Writer) servermigrate.Options {
	return servermigrate.Options{
		BatchSize:          migrateBatchSize,
		IgnoreSourceTables: append([]string(nil), migrateIgnoreSourceTables...),
		SourceRunningOK:    migrateSourceRunningOK,
		Logf: func(format string, args ...any) {
			_, _ = fmt.Fprintf(statusOut, "  "+format+"\n", args...)
		},
	}
}

func executeServerMigrate(
	ctx context.Context,
	out, statusOut io.Writer,
	jsonOut bool,
	opts servermigrate.Options,
	runFn func(context.Context, servermigrate.Options) (*servermigrate.Report, error),
) error {
	_, _ = fmt.Fprintf(statusOut, "Notice: %s\n", servermigrate.OperatorNotice)
	_, _ = fmt.Fprintln(statusOut, "Migrating Hub tables...")
	report, err := runFn(ctx, opts)
	if report != nil {
		if jsonOut {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			if encErr := enc.Encode(report); encErr != nil && err == nil {
				return fmt.Errorf("encoding JSON report: %w", encErr)
			}
		} else {
			report.FormatTable(out)
		}
	}
	if err != nil {
		return fmt.Errorf("migration failed: %w", err)
	}
	_, _ = fmt.Fprintf(statusOut, "Notice: %s\n", servermigrate.OperatorNotice)
	return nil
}

// parseSQLiteSourceDSN normalizes the --from value into a modernc.org/sqlite DSN
// and returns the bare filesystem path (for --drop-source). It accepts:
//
//	sqlite:///abs/path/hub.db   -> /abs/path/hub.db
//	sqlite://rel/path/hub.db    -> rel/path/hub.db
//	file:/abs/path/hub.db       -> passed through, path extracted
//	/abs/path/hub.db            -> bare path
func parseSQLiteSourceDSN(raw string) (dsn, path string, err error) {
	if raw == "" {
		return "", "", newUsageError("--from is required")
	}
	switch {
	case strings.HasPrefix(raw, "sqlite://"):
		path = strings.TrimPrefix(raw, "sqlite://")
		// sqlite:///abs -> "/abs"; an extra leading slash denotes an absolute path.
	case strings.HasPrefix(raw, "sqlite:"):
		path = strings.TrimPrefix(raw, "sqlite:")
	case strings.HasPrefix(raw, "file://"):
		path = strings.TrimPrefix(raw, "file://")
		if i := strings.IndexByte(path, '?'); i >= 0 {
			path = path[:i]
		}
	case strings.HasPrefix(raw, "file:"):
		path = strings.TrimPrefix(raw, "file:")
		// Strip any query parameters from the extracted path.
		if i := strings.IndexByte(path, '?'); i >= 0 {
			path = path[:i]
		}
	default:
		path = raw
	}
	if path == "" {
		return "", "", newUsageError("could not determine sqlite file path from %q", raw)
	}
	// cache=shared matches how the hub opens its SQLite database elsewhere.
	dsn = "file:" + path + "?cache=shared"
	return dsn, path, nil
}

// parsePostgresDestDSN validates the --to value and returns a DSN the pgx
// stdlib driver accepts. Both URL-style ("postgres://...") and keyword/value
// ("host=... port=...") DSNs are passed through unchanged.
func parsePostgresDestDSN(raw string) (string, error) {
	if raw == "" {
		return "", newUsageError("--to is required")
	}
	if strings.HasPrefix(raw, "postgres://") ||
		strings.HasPrefix(raw, "postgresql://") ||
		strings.Contains(raw, "host=") {
		return raw, nil
	}
	return "", newUsageError("--to must be a PostgreSQL DSN (postgres://... or host=...), got %q", servermigrate.RedactDSN(raw))
}

// serverMigrateAllowShadowedSchema reads server.database.allow_shadowed_schema
// for server migrate's destination guard, which is the same PostgreSQL
// search_path shadow guard and override as server start (ptone/scion#4432).
// The setting comes from the server settings and the environment
// (SCION_SERVER_DATABASE_ALLOWSHADOWEDSCHEMA) the way server start reads it.
// With no settings file this is the default, false, unless the environment
// sets it. A settings file or SCION_SERVER_* environment that does not load
// fails the command, as it fails server start.
func serverMigrateAllowShadowedSchema() (bool, error) {
	cfg, err := config.LoadGlobalConfig(serverConfigPath)
	if err != nil {
		return false, fmt.Errorf("loading server config for server.database.allow_shadowed_schema: %w", err)
	}
	return cfg.Database.AllowShadowedSchema, nil
}

func serverMigrateRelayRole() (string, error) {
	cfg, err := config.LoadGlobalConfig(serverConfigPath)
	if err != nil {
		return "", fmt.Errorf("loading server config for server.database.relay_role: %w", err)
	}
	return cfg.Database.RelayRole, nil
}

// dropSQLiteFile removes the SQLite database file and any WAL/SHM/journal
// sidecar files left next to it.
func dropSQLiteFile(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
