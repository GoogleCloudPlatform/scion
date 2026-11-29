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
	"sort"

	"github.com/jackc/pgx/v5"
)

// SequenceInfo describes a PostgreSQL serial/identity sequence attached to a
// table column.
type SequenceInfo struct {
	Table    string
	Column   string
	Sequence string
}

// SequenceReport records the result of resetting a single PostgreSQL sequence.
type SequenceReport struct {
	Table    string `json:"table"`
	Column   string `json:"column"`
	Sequence string `json:"sequence"`
	Value    int64  `json:"value"`
	IsCalled bool   `json:"is_called"`
}

type queryRunner interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// DiscoverSequences queries the target PostgreSQL catalog for every column in
// tables that is backed by a serial or identity sequence.
func DiscoverSequences(ctx context.Context, q queryRunner, tables []string) ([]SequenceInfo, error) {
	if len(tables) == 0 {
		return nil, nil
	}
	tableSet := make(map[string]bool, len(tables))
	for _, t := range tables {
		tableSet[t] = true
	}

	rows, err := q.QueryContext(ctx, `
		SELECT table_name,
		       column_name,
		       pg_get_serial_sequence(quote_ident(table_name), column_name) AS seq_name
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		ORDER BY table_name, ordinal_position
	`)
	if err != nil {
		return nil, fmt.Errorf("discovering target sequences: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []SequenceInfo
	for rows.Next() {
		var tbl, col string
		var seq sql.NullString
		if err := rows.Scan(&tbl, &col, &seq); err != nil {
			return nil, fmt.Errorf("scanning sequence metadata: %w", err)
		}
		if !seq.Valid || seq.String == "" {
			continue
		}
		if !tableSet[tbl] {
			continue
		}
		out = append(out, SequenceInfo{
			Table:    tbl,
			Column:   col,
			Sequence: seq.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating sequence metadata: %w", err)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Table != out[j].Table {
			return out[i].Table < out[j].Table
		}
		return out[i].Column < out[j].Column
	})
	return out, nil
}

// resetSequences resets every sequence discovered on tables inside dstTx so
// subsequent inserts without explicit IDs start at MAX(col)+1 (or 1 if empty).
func resetSequences(ctx context.Context, dstTx *sql.Tx, tables []string) ([]SequenceReport, error) {
	seqs, err := DiscoverSequences(ctx, dstTx, tables)
	if err != nil {
		return nil, err
	}

	reports := make([]SequenceReport, 0, len(seqs))
	for _, s := range seqs {
		qTbl := pgx.Identifier{s.Table}.Sanitize()
		qCol := pgx.Identifier{s.Column}.Sanitize()

		var maxVal sql.NullInt64
		maxQ := fmt.Sprintf("SELECT MAX(%s) FROM %s", qCol, qTbl)
		if err := dstTx.QueryRowContext(ctx, maxQ).Scan(&maxVal); err != nil {
			return nil, fmt.Errorf("reading max(%s.%s): %w", s.Table, s.Column, err)
		}

		setVal := int64(1)
		isCalled := false
		if maxVal.Valid {
			setVal = maxVal.Int64
			isCalled = true
		}

		var got int64
		if err := dstTx.QueryRowContext(ctx, "SELECT setval($1, $2, $3)", s.Sequence, setVal, isCalled).Scan(&got); err != nil {
			return nil, fmt.Errorf("resetting sequence %s (%s.%s): %w", s.Sequence, s.Table, s.Column, err)
		}
		reports = append(reports, SequenceReport{
			Table:    s.Table,
			Column:   s.Column,
			Sequence: s.Sequence,
			Value:    got,
			IsCalled: isCalled,
		})
	}
	return reports, nil
}
