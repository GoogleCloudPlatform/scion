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

package servermigrate

import (
	"context"
	"database/sql"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
)

const (
	StatusOK             = "ok"
	StatusExcluded       = "excluded"
	StatusNotYetMigrated = "not yet migrated"
	StatusMismatch       = "mismatch"
)

// TableReport captures the per-table outcome of a migration run.
type TableReport struct {
	Table    string   `json:"table"`
	Strategy Strategy `json:"strategy"`
	Source   int      `json:"source"`
	Filtered int      `json:"filtered"`
	Target   int      `json:"target"`
	Status   string   `json:"status"`
	Note     string   `json:"note,omitempty"`
}

// Report is the aggregate outcome of servermigrate.Run.
type Report struct {
	Tables    []TableReport    `json:"tables"`
	Sequences []SequenceReport `json:"sequences"`
	Committed bool             `json:"committed"`
}

// FormatTable writes a human-readable tabular summary of the migration report.
func (r *Report) FormatTable(w io.Writer) {
	_, _ = fmt.Fprintf(w, "%-36s %8s %8s %8s  %s\n", "TABLE", "SOURCE", "FILTERED", "TARGET", "STATUS")
	copied := 0
	excluded := 0
	unmigrated := 0
	totalRows := 0
	for _, t := range r.Tables {
		status := t.Status
		if t.Note != "" {
			status = fmt.Sprintf("%s (%s)", t.Status, t.Note)
		}
		_, _ = fmt.Fprintf(w, "%-36s %8d %8d %8d  %s\n", t.Table, t.Source, t.Filtered, t.Target, status)
		switch t.Status {
		case StatusOK:
			copied++
			totalRows += t.Target
		case StatusExcluded:
			excluded++
		case StatusNotYetMigrated:
			unmigrated++
		}
	}
	for _, s := range r.Sequences {
		_, _ = fmt.Fprintf(w, "sequence %s.%s -> %d (is_called=%v)\n", s.Table, s.Column, s.Value, s.IsCalled)
	}
	outcome := "rolled back"
	if r.Committed {
		outcome = "committed"
	}
	_, _ = fmt.Fprintf(w, "Summary: %d tables copied, %d excluded, %d not yet migrated, %d rows, %d sequences reset — %s\n",
		copied, excluded, unmigrated, totalRows, len(r.Sequences), outcome)
}

func countTableSQLite(ctx context.Context, tx *sql.Tx, table string) (int, error) {
	var n int
	q := fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteSQLiteIdent(table))
	if err := tx.QueryRowContext(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("counting source table %s: %w", table, err)
	}
	return n, nil
}

func countTablePostgres(ctx context.Context, tx *sql.Tx, table string) (int, error) {
	var n int
	q := fmt.Sprintf("SELECT COUNT(*) FROM %s", pgx.Identifier{table}.Sanitize())
	if err := tx.QueryRowContext(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("counting target table %s: %w", table, err)
	}
	return n, nil
}
