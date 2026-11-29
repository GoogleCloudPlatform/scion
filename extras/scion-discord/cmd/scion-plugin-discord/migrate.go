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

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/GoogleCloudPlatform/scion/extras/scion-discord/internal/discord"
)

func runMigrate() {
	if err := runMigrateArgs(os.Args[2:], os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
}

func runMigrateArgs(args []string, stdout, stderr io.Writer) error {
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fromPath := fs.String("from", "", "Path to source SQLite database")
	toURL := fs.String("to", "", "Postgres connection URL")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *fromPath == "" || *toURL == "" || fs.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, "Usage: scion-plugin-discord migrate --from <sqlite-path> --to <postgres-url>")
		return fmt.Errorf("invalid arguments")
	}

	log.Info("Starting SQLite to Postgres migration", "from", *fromPath, "to", "(redacted)")

	ctx := context.Background()
	report, err := discord.MigrateSQLiteToPostgres(ctx, *fromPath, *toURL, log)
	if err != nil {
		log.Error("Migration failed", "error", err)
		return err
	}

	log.Info("Migration complete")
	printMigrationReport(stdout, report)
	return nil
}

func printMigrationReport(w io.Writer, report *discord.MigrationReport) {
	if report == nil {
		return
	}
	_, _ = fmt.Fprintln(w, "\nVerified row counts (source -> target):")
	for _, t := range report.Tables {
		_, _ = fmt.Fprintf(w, "  %-22s -> %-30s %d -> %d\n", t.SourceTable, t.TargetTable, t.SourceCount, t.TargetCount)
	}
	if len(report.Skipped) > 0 {
		_, _ = fmt.Fprintln(w, "\nSkipped ephemeral tables:")
		for _, s := range report.Skipped {
			_, _ = fmt.Fprintf(w, "  %-22s (%s)\n", s.SourceTable, s.Reason)
		}
	}
}
