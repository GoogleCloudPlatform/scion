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
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
)

// rawColumnDefaults maps "table.column" to a reason when a nullable/defaulted
// target column is intentionally allowed to be absent on an older source.
var rawColumnDefaults = map[string]string{}

// ignoredSourceColumns maps "table.column" to a reason when an extra column on
// SQLite is intentionally dropped rather than failing closed.
var ignoredSourceColumns = map[string]string{}

// sqliteTimestampLayouts are the four timestamp text layouts accepted from
// SQLite TEXT columns when migrating into PostgreSQL TIMESTAMPTZ.
var sqliteTimestampLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.000000000Z",
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

func supportedRawDataType(dataType string) bool {
	switch strings.ToLower(strings.TrimSpace(dataType)) {
	case "timestamp with time zone",
		"boolean",
		"bigint", "integer", "smallint",
		"text", "character varying",
		"bytea",
		"jsonb", "json",
		"uuid":
		return true
	default:
		return false
	}
}

func introspectTargetColumns(ctx context.Context, db *sql.DB, table string) ([]ColumnMeta, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT column_name, data_type, is_nullable, (column_default IS NOT NULL), ordinal_position
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = $1
		ORDER BY ordinal_position
	`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var cols []ColumnMeta
	for rows.Next() {
		var col ColumnMeta
		var nullable string
		if err := rows.Scan(&col.Name, &col.DataType, &nullable, &col.HasDefault, &col.Ordinal); err != nil {
			return nil, err
		}
		col.IsNullable = strings.EqualFold(nullable, "YES")
		cols = append(cols, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("no columns found on target table %s", table)
	}
	return cols, nil
}

type sqliteColInfo struct {
	name string
	pk   int
}

func introspectSourceColumns(ctx context.Context, srcTx *sql.Tx, table string) (map[string]sqliteColInfo, []string, error) {
	q := fmt.Sprintf("PRAGMA table_info(%s)", quoteSQLiteIdent(table))
	rows, err := srcTx.QueryContext(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	cols := make(map[string]sqliteColInfo)
	var pkCols []sqliteColInfo
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, nil, err
		}
		info := sqliteColInfo{name: name, pk: pk}
		cols[name] = info
		if pk > 0 {
			pkCols = append(pkCols, info)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(cols) == 0 {
		return nil, nil, fmt.Errorf("source table %s does not exist or has no columns", table)
	}
	sort.Slice(pkCols, func(i, j int) bool { return pkCols[i].pk < pkCols[j].pk })
	pkNames := make([]string, len(pkCols))
	for i, c := range pkCols {
		pkNames[i] = c.name
	}
	return cols, pkNames, nil
}

func resolveRawCopyColumns(table string, targetCols []ColumnMeta, srcCols map[string]sqliteColInfo) ([]ColumnMeta, error) {
	targetColSet := make(map[string]bool, len(targetCols))
	copyCols := make([]ColumnMeta, 0, len(targetCols))
	for _, tc := range targetCols {
		targetColSet[tc.Name] = true
		if _, ok := srcCols[tc.Name]; !ok {
			if _, allowed := rawColumnDefaults[table+"."+tc.Name]; allowed && (tc.IsNullable || tc.HasDefault) {
				continue
			}
			return nil, fmt.Errorf("source table %s is missing required column %s (source schema too old)", table, tc.Name)
		}
		copyCols = append(copyCols, tc)
	}
	var unexpected []string
	for srcName := range srcCols {
		if targetColSet[srcName] {
			continue
		}
		if _, ignored := ignoredSourceColumns[table+"."+srcName]; ignored {
			continue
		}
		unexpected = append(unexpected, srcName)
	}
	if len(unexpected) > 0 {
		sort.Strings(unexpected)
		return nil, fmt.Errorf("source table %s has unexpected column %s not present on target", table, strings.Join(unexpected, ", "))
	}
	return copyCols, nil
}

func copyRawTable(ctx context.Context, srcTx, dstTx *sql.Tx, tp TablePlan, userMaxRows int) (int, error) {
	if len(tp.Columns) == 0 {
		return 0, fmt.Errorf("raw copy table %s has no introspected target columns", tp.Name)
	}

	srcCols, pkCols, err := introspectSourceColumns(ctx, srcTx, tp.Name)
	if err != nil {
		return 0, fmt.Errorf("introspecting source table %s: %w", tp.Name, err)
	}

	// Validate source vs target column sets.
	copyCols, err := resolveRawCopyColumns(tp.Name, tp.Columns, srcCols)
	if err != nil {
		return 0, err
	}

	// Build source SELECT query with deterministic ordering.
	srcColExprs := make([]string, len(copyCols))
	dstColExprs := make([]string, len(copyCols))
	for i, c := range copyCols {
		srcColExprs[i] = quoteSQLiteIdent(c.Name)
		dstColExprs[i] = pgx.Identifier{c.Name}.Sanitize()
	}

	var orderExprs []string
	if len(pkCols) > 0 {
		orderExprs = make([]string, len(pkCols))
		for i, pk := range pkCols {
			orderExprs[i] = quoteSQLiteIdent(pk)
		}
	} else {
		orderExprs = []string{"rowid"}
	}

	batchSize := entc.RowsPerStmt(len(copyCols), userMaxRows)
	selectSQL := fmt.Sprintf("SELECT %s FROM %s ORDER BY %s LIMIT ? OFFSET ?",
		strings.Join(srcColExprs, ", "),
		quoteSQLiteIdent(tp.Name),
		strings.Join(orderExprs, ", "),
	)

	totalInserted := 0
	rowOrdinal := 0
	for offset := 0; ; offset += batchSize {
		rows, err := srcTx.QueryContext(ctx, selectSQL, batchSize, offset)
		if err != nil {
			return totalInserted, fmt.Errorf("querying source %s at offset %d: %w", tp.Name, offset, err)
		}

		batchRows := make([][]any, 0, batchSize)
		for rows.Next() {
			rawVals := make([]any, len(copyCols))
			ptrs := make([]any, len(copyCols))
			for i := range rawVals {
				ptrs[i] = &rawVals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				return totalInserted, fmt.Errorf("scanning source %s row %d: %w", tp.Name, rowOrdinal, err)
			}

			converted := make([]any, len(copyCols))
			for i, col := range copyCols {
				cv, err := convertRawValue(tp.Name, col.Name, col.DataType, col.IsNullable, rowOrdinal, rawVals[i])
				if err != nil {
					_ = rows.Close()
					return totalInserted, err
				}
				converted[i] = cv
			}
			batchRows = append(batchRows, converted)
			rowOrdinal++
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return totalInserted, fmt.Errorf("iterating source %s: %w", tp.Name, err)
		}
		_ = rows.Close()

		if len(batchRows) == 0 {
			break
		}

		if err := insertRawBatch(ctx, dstTx, tp.Name, dstColExprs, batchRows); err != nil {
			return totalInserted, fmt.Errorf("inserting %s (rows %d..%d): %w",
				tp.Name, rowOrdinal-len(batchRows), rowOrdinal-1, err)
		}
		totalInserted += len(batchRows)

		if len(batchRows) < batchSize {
			break
		}
	}

	return totalInserted, nil
}

func insertRawBatch(ctx context.Context, dstTx *sql.Tx, table string, quotedCols []string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	numCols := len(quotedCols)
	args := make([]any, 0, len(rows)*numCols)
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	b.WriteString(pgx.Identifier{table}.Sanitize())
	b.WriteString(" (")
	b.WriteString(strings.Join(quotedCols, ", "))
	b.WriteString(") VALUES ")

	paramIdx := 1
	for rIdx, row := range rows {
		if rIdx > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for cIdx, val := range row {
			if cIdx > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(paramIdx))
			paramIdx++
			args = append(args, val)
		}
		b.WriteByte(')')
	}

	_, err := dstTx.ExecContext(ctx, b.String(), args...)
	return err
}

// convertRawValue converts a value scanned from SQLite into the Go type
// expected by pgx for targetType. Error messages name table, column, and row
// ordinal, never the raw value or primary key.
func convertRawValue(table, col, targetType string, nullable bool, rowIdx int, val any) (any, error) {
	if val == nil {
		return nil, nil
	}
	// Detach []byte buffers owned by the driver.
	if b, ok := val.([]byte); ok {
		cp := make([]byte, len(b))
		copy(cp, b)
		val = cp
	}

	switch strings.ToLower(strings.TrimSpace(targetType)) {
	case "timestamp with time zone":
		return convertTimestamp(table, col, nullable, rowIdx, val)
	case "boolean":
		return convertBool(table, col, rowIdx, val)
	case "bigint", "integer", "smallint":
		return convertInt64(table, col, rowIdx, val)
	case "text", "character varying":
		return convertText(table, col, rowIdx, val)
	case "bytea":
		return convertBytes(table, col, rowIdx, val)
	case "jsonb", "json":
		return convertJSON(table, col, rowIdx, val)
	case "uuid":
		return convertUUID(table, col, rowIdx, val)
	default:
		return nil, fmt.Errorf("%s.%s row %d: unsupported target column type %q", table, col, rowIdx, targetType)
	}
}

func convertTimestamp(table, col string, nullable bool, rowIdx int, val any) (any, error) {
	switch v := val.(type) {
	case time.Time:
		return v.UTC().Truncate(time.Microsecond), nil
	case string:
		return parseSQLiteTimestamp(table, col, nullable, rowIdx, v)
	case []byte:
		return parseSQLiteTimestamp(table, col, nullable, rowIdx, string(v))
	case int64:
		return nil, fmt.Errorf("%s.%s row %d: integer unix timestamp is not accepted for timestamptz", table, col, rowIdx)
	default:
		return nil, fmt.Errorf("%s.%s row %d: unexpected source type %T for timestamptz", table, col, rowIdx, val)
	}
}

func parseSQLiteTimestamp(table, col string, nullable bool, rowIdx int, s string) (any, error) {
	if s == "" {
		if nullable {
			return nil, nil
		}
		return nil, fmt.Errorf("%s.%s row %d: empty string in non-nullable timestamptz column", table, col, rowIdx)
	}
	for _, layout := range sqliteTimestampLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Truncate(time.Microsecond), nil
		}
	}
	return nil, fmt.Errorf("%s.%s row %d: unparseable timestamp value", table, col, rowIdx)
}

func convertBool(table, col string, rowIdx int, val any) (any, error) {
	switch v := val.(type) {
	case bool:
		return v, nil
	case int64:
		switch v {
		case 0:
			return false, nil
		case 1:
			return true, nil
		default:
			return nil, fmt.Errorf("%s.%s row %d: out-of-range integer for boolean", table, col, rowIdx)
		}
	case string:
		return parseBoolText(table, col, rowIdx, v)
	case []byte:
		return parseBoolText(table, col, rowIdx, string(v))
	default:
		return nil, fmt.Errorf("%s.%s row %d: unexpected source type %T for boolean", table, col, rowIdx, val)
	}
}

func parseBoolText(table, col string, rowIdx int, s string) (any, error) {
	switch strings.ToLower(s) {
	case "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	default:
		return nil, fmt.Errorf("%s.%s row %d: invalid text value for boolean", table, col, rowIdx)
	}
}

func convertInt64(table, col string, rowIdx int, val any) (any, error) {
	switch v := val.(type) {
	case int64:
		return v, nil
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s.%s row %d: non-numeric text for integer column", table, col, rowIdx)
		}
		return n, nil
	case []byte:
		n, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s.%s row %d: non-numeric bytes for integer column", table, col, rowIdx)
		}
		return n, nil
	default:
		return nil, fmt.Errorf("%s.%s row %d: unexpected source type %T for integer", table, col, rowIdx, val)
	}
}

func convertText(table, col string, rowIdx int, val any) (any, error) {
	switch v := val.(type) {
	case string:
		return v, nil
	case []byte:
		if !utf8.Valid(v) {
			return nil, fmt.Errorf("%s.%s row %d: invalid UTF-8 bytes for text column", table, col, rowIdx)
		}
		return string(v), nil
	default:
		return nil, fmt.Errorf("%s.%s row %d: unexpected source type %T for text", table, col, rowIdx, val)
	}
}

func convertBytes(table, col string, rowIdx int, val any) (any, error) {
	switch v := val.(type) {
	case []byte:
		return v, nil
	default:
		return nil, fmt.Errorf("%s.%s row %d: unexpected source type %T for bytea", table, col, rowIdx, val)
	}
}

func convertJSON(table, col string, rowIdx int, val any) (any, error) {
	var raw []byte
	switch v := val.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return nil, fmt.Errorf("%s.%s row %d: unexpected source type %T for json", table, col, rowIdx, val)
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("%s.%s row %d: invalid JSON value", table, col, rowIdx)
	}
	return string(raw), nil
}

func convertUUID(table, col string, rowIdx int, val any) (any, error) {
	switch v := val.(type) {
	case string:
		u, err := uuid.Parse(v)
		if err != nil {
			return nil, fmt.Errorf("%s.%s row %d: invalid uuid text", table, col, rowIdx)
		}
		return u.String(), nil
	case []byte:
		if len(v) == 16 {
			u, err := uuid.FromBytes(v)
			if err != nil {
				return nil, fmt.Errorf("%s.%s row %d: invalid 16-byte uuid", table, col, rowIdx)
			}
			return u.String(), nil
		}
		u, err := uuid.ParseBytes(v)
		if err != nil {
			return nil, fmt.Errorf("%s.%s row %d: invalid uuid bytes", table, col, rowIdx)
		}
		return u.String(), nil
	default:
		return nil, fmt.Errorf("%s.%s row %d: unexpected source type %T for uuid", table, col, rowIdx, val)
	}
}

func quoteSQLiteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
