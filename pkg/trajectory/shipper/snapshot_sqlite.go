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

package shipper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	_ "modernc.org/sqlite" // Pure-Go SQLite driver ("sqlite")
)

const sqliteSnapshotBusyTimeoutMS = 5000

var allowedSQLiteTableNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// afterPreValidateSchemaHook is an optional test-only hook invoked between
// pre-VACUUM schema validation and VACUUM INTO so unit tests can deterministically
// simulate concurrent DDL changes during that window.
var afterPreValidateSchemaHook func(ctx context.Context, srcPath string) error

// VacuumSQLiteSnapshot opens srcPath read-only with modernc.org/sqlite
// (mode=ro, busy_timeout) and produces a consistent, standalone point-in-time
// SQLite database file at dstPath.
//
// When ctx carries a non-empty allowlist via WithSnapshotAllowedTables, a fresh
// destination database is created containing ONLY the allowlisted tables' DDL
// and rows (default-deny; non-allowlisted tables are never read or written).
// Otherwise, VACUUM INTO dstPath copies the entire database.
//
// Security invariant: root (euid == 0) must never parse agent-writable SQLite
// databases in-process. When invoked as root, VacuumSQLiteSnapshot fails closed
// with ErrRootSQLiteRefused; root callers must inject a privilege-dropped
// SnapshotProducer (for example via sciontool's dropped-UID internal subcommand).
func VacuumSQLiteSnapshot(ctx context.Context, srcPath, dstPath string) error {
	if isRootUser() {
		return ErrRootSQLiteRefused
	}
	return vacuumSQLiteSnapshotUnchecked(ctx, srcPath, dstPath)
}

// VacuumSQLiteSnapshotInCurrentProcess produces a point-in-time SQLite snapshot
// (or allowlist-filtered SQLite copy when WithSnapshotAllowedTables is set on
// ctx) in the current process without an euid == 0 check.
// Intended ONLY for the already-privilege-dropped child process (such as
// `sciontool internal vacuum-sqlite`) or non-root callers.
func VacuumSQLiteSnapshotInCurrentProcess(ctx context.Context, srcPath, dstPath string) error {
	return vacuumSQLiteSnapshotUnchecked(ctx, srcPath, dstPath)
}

func vacuumSQLiteSnapshotUnchecked(ctx context.Context, srcPath, dstPath string) error {
	if strings.TrimSpace(srcPath) == "" || strings.TrimSpace(dstPath) == "" {
		return errors.New("shipper: srcPath and dstPath are required for SQLite snapshot")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if allowedTables := SnapshotAllowedTablesFromContext(ctx); len(allowedTables) > 0 {
		return copyAllowlistedSQLiteTablesUnchecked(ctx, srcPath, dstPath, allowedTables)
	}

	dsn := sqliteReadOnlyDSN(srcPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open sqlite source %s: %w", srcPath, err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	var expected map[string][]string
	if schemaProfile := SnapshotSchemaProfileFromContext(ctx); schemaProfile != "" {
		var ok bool
		expected, ok = ExpectedSQLiteSchemaForProfile(schemaProfile)
		if !ok {
			return fmt.Errorf("%w: unknown schema profile %q", ErrSnapshotSchemaMismatch, schemaProfile)
		}
		if _, err := db.ExecContext(ctx, "PRAGMA trusted_schema = OFF"); err != nil {
			return fmt.Errorf("sqlite PRAGMA trusted_schema = OFF: %w", err)
		}
		if err := validateSQLiteSchemaDB(ctx, db, expected); err != nil {
			return err
		}
		if afterPreValidateSchemaHook != nil {
			if err := afterPreValidateSchemaHook(ctx, srcPath); err != nil {
				return err
			}
		}
	}

	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dstPath); err != nil {
		return fmt.Errorf("sqlite VACUUM INTO: %w", err)
	}
	if expected != nil {
		if err := ValidateSQLiteSchema(ctx, dstPath, expected); err != nil {
			removeSQLiteFileAndSidecars(dstPath)
			return err
		}
	}
	return nil
}

// copyAllowlistedSQLiteTablesUnchecked builds a fresh SQLite database at dstPath
// containing ONLY the tables named in allowedTables (and their rows) read from
// srcPath via a read-only ATTACH inside a single deferred transaction.
//
// Non-allowlisted tables, triggers, views, secondary indexes, virtual tables,
// and sqlite_* internal tables are never queried or copied into dstPath, so
// excluded data (such as credentials) never touches dstPath or its freed pages.
func copyAllowlistedSQLiteTablesUnchecked(ctx context.Context, srcPath, dstPath string, allowedTables []string) error {
	validated, allowSet, err := validateAllowedSQLiteTables(allowedTables)
	if err != nil {
		return err
	}

	if _, err := os.Lstat(dstPath); err == nil {
		return fmt.Errorf("shipper: sqlite snapshot destination %s already exists", dstPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat sqlite snapshot destination %s: %w", dstPath, err)
	}

	db, err := sql.Open("sqlite", sqliteWriteDSN(dstPath))
	if err != nil {
		return fmt.Errorf("open sqlite destination %s: %w", dstPath, err)
	}
	db.SetMaxOpenConns(1)

	succeeded := false
	dbClosed := false
	defer func() {
		if !dbClosed {
			_ = db.Close()
		}
		if !succeeded {
			removeSQLiteFileAndSidecars(dstPath)
		}
	}()

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite destination connection: %w", err)
	}
	connClosed := false
	defer func() {
		if !connClosed {
			_ = conn.Close()
		}
	}()

	// Harden the destination connection BEFORE attaching the untrusted source.
	for _, pragma := range []string{
		"PRAGMA foreign_keys = OFF",
		"PRAGMA trusted_schema = OFF",
		"PRAGMA cell_size_check = ON",
		"PRAGMA journal_mode = DELETE",
	} {
		if _, err := conn.ExecContext(ctx, pragma); err != nil {
			return fmt.Errorf("sqlite %s: %w", pragma, err)
		}
	}

	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS src", sqliteReadOnlyDSN(srcPath)); err != nil {
		return fmt.Errorf("sqlite ATTACH source %s: %w", srcPath, err)
	}
	attached := true
	defer func() {
		if attached {
			_, _ = conn.ExecContext(context.Background(), "DETACH DATABASE src")
		}
	}()

	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return fmt.Errorf("sqlite BEGIN DEFERRED: %w", err)
	}
	inTx := true
	defer func() {
		if inTx {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	placeholders := make([]string, len(validated))
	args := make([]any, len(validated))
	for i, tbl := range validated {
		placeholders[i] = "?"
		args[i] = tbl
	}
	masterQuery := fmt.Sprintf(
		"SELECT name, sql FROM src.sqlite_master WHERE type = 'table' AND name IN (%s) ORDER BY name ASC",
		strings.Join(placeholders, ", "),
	)
	rows, err := conn.QueryContext(ctx, masterQuery, args...)
	if err != nil {
		return fmt.Errorf("query src.sqlite_master: %w", err)
	}
	type tableDef struct {
		name string
		ddl  string
	}
	var tables []tableDef
	for rows.Next() {
		var name string
		var ddl sql.NullString
		if err := rows.Scan(&name, &ddl); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan src.sqlite_master: %w", err)
		}
		if _, ok := allowSet[name]; !ok {
			_ = rows.Close()
			return fmt.Errorf("shipper: unexpected non-allowlisted table %q returned from sqlite_master", name)
		}
		if !ddl.Valid {
			_ = rows.Close()
			return fmt.Errorf("shipper: table %q has NULL DDL in sqlite_master", name)
		}
		if err := validateCreateTableDDL(name, ddl.String); err != nil {
			_ = rows.Close()
			return fmt.Errorf("shipper: unsafe DDL for table %q: %w", name, err)
		}
		tables = append(tables, tableDef{name: name, ddl: ddl.String})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate src.sqlite_master: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close src.sqlite_master rows: %w", err)
	}

	if len(tables) == 0 {
		return ErrSnapshotNoAllowlistedTables
	}

	for _, tbl := range tables {
		if _, err := conn.ExecContext(ctx, tbl.ddl); err != nil {
			return fmt.Errorf("create allowlisted table %q: %w", tbl.name, err)
		}
		quotedTable := quoteSQLiteIdent(tbl.name)
		// PRAGMA table_info returns only non-generated columns in ordinal order,
		// so GENERATED ALWAYS AS columns are skipped cleanly on INSERT.
		colRows, err := conn.QueryContext(ctx, "PRAGMA main.table_info("+quotedTable+")")
		if err != nil {
			return fmt.Errorf("inspect columns for table %q: %w", tbl.name, err)
		}
		var quotedCols []string
		for colRows.Next() {
			var (
				cid       int
				colName   string
				colType   sql.NullString
				notNull   int
				dfltValue sql.NullString
				pk        int
			)
			if err := colRows.Scan(&cid, &colName, &colType, &notNull, &dfltValue, &pk); err != nil {
				_ = colRows.Close()
				return fmt.Errorf("scan table_info for %q: %w", tbl.name, err)
			}
			quotedCols = append(quotedCols, quoteSQLiteIdent(colName))
		}
		if err := colRows.Err(); err != nil {
			_ = colRows.Close()
			return fmt.Errorf("iterate table_info for %q: %w", tbl.name, err)
		}
		if err := colRows.Close(); err != nil {
			return fmt.Errorf("close table_info for %q: %w", tbl.name, err)
		}
		if len(quotedCols) == 0 {
			return fmt.Errorf("shipper: allowlisted table %q has no copyable columns", tbl.name)
		}

		colList := strings.Join(quotedCols, ", ")
		insertSQL := fmt.Sprintf("INSERT INTO main.%s (%s) SELECT %s FROM src.%s",
			quotedTable, colList, colList, quotedTable)
		if _, err := conn.ExecContext(ctx, insertSQL); err != nil {
			return fmt.Errorf("copy rows for table %q: %w", tbl.name, err)
		}
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("sqlite COMMIT: %w", err)
	}
	inTx = false

	if _, err := conn.ExecContext(ctx, "DETACH DATABASE src"); err != nil {
		return fmt.Errorf("sqlite DETACH src: %w", err)
	}
	attached = false

	connClosed = true
	if err := conn.Close(); err != nil {
		return fmt.Errorf("close sqlite destination connection: %w", err)
	}
	dbClosed = true
	if err := db.Close(); err != nil {
		return fmt.Errorf("close sqlite destination %s: %w", dstPath, err)
	}

	succeeded = true
	return nil
}

func validateAllowedSQLiteTables(tables []string) ([]string, map[string]struct{}, error) {
	if len(tables) == 0 {
		return nil, nil, errors.New("shipper: allowlisted SQLite table list is empty")
	}
	seen := make(map[string]struct{}, len(tables))
	out := make([]string, 0, len(tables))
	for _, t := range tables {
		if !allowedSQLiteTableNamePattern.MatchString(t) {
			return nil, nil, fmt.Errorf("shipper: invalid allowlisted SQLite table name %q", t)
		}
		if strings.HasPrefix(strings.ToLower(t), "sqlite_") {
			return nil, nil, fmt.Errorf("shipper: internal SQLite table %q is not permitted in allowlist", t)
		}
		if _, dup := seen[t]; dup {
			return nil, nil, fmt.Errorf("shipper: duplicate allowlisted SQLite table name %q", t)
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	sort.Strings(out)
	return out, seen, nil
}

type sqlToken struct {
	text   string
	quoted bool
}

// validateCreateTableDDL enforces that ddl from an untrusted src.sqlite_master
// is a single plain CREATE TABLE [IF NOT EXISTS] <expectedTable> (...) statement.
// It rejects CREATE VIRTUAL TABLE, CREATE TEMP TABLE, schema-qualified names,
// CREATE TABLE ... AS SELECT, and multi-statement SQL injection via ';'.
func validateCreateTableDDL(expectedTable, ddl string) error {
	trimmed := strings.TrimSpace(ddl)
	if trimmed == "" {
		return errors.New("empty DDL")
	}

	var head []sqlToken
	const maxHeadTokens = 7

	i := 0
	n := len(trimmed)
	sawSemicolon := false
	for i < n {
		c := trimmed[i]
		// Skip ASCII whitespace.
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' {
			i++
			continue
		}
		// Skip -- line comments.
		if c == '-' && i+1 < n && trimmed[i+1] == '-' {
			i += 2
			for i < n && trimmed[i] != '\n' {
				i++
			}
			continue
		}
		// Skip /* ... */ block comments.
		if c == '/' && i+1 < n && trimmed[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if trimmed[i] == '*' && trimmed[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return errors.New("unterminated block comment in DDL")
			}
			continue
		}

		// Any non-whitespace, non-comment token after a semicolon means
		// multiple SQL statements — fail closed.
		if sawSemicolon {
			return errors.New("multiple SQL statements are not permitted in DDL")
		}

		if c == ';' {
			sawSemicolon = true
			i++
			continue
		}

		// Single-quoted string literal ('...' with '' escapes).
		if c == '\'' {
			i++
			closed := false
			for i < n {
				if trimmed[i] == '\'' {
					if i+1 < n && trimmed[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return errors.New("unterminated string literal in DDL")
			}
			if len(head) < maxHeadTokens {
				head = append(head, sqlToken{text: "'", quoted: true})
			}
			continue
		}

		// Double-quoted or backtick-quoted identifier.
		if c == '"' || c == '`' {
			quote := c
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				if trimmed[i] == quote {
					if i+1 < n && trimmed[i+1] == quote {
						sb.WriteByte(quote)
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				sb.WriteByte(trimmed[i])
				i++
			}
			if !closed {
				return errors.New("unterminated quoted identifier in DDL")
			}
			if len(head) < maxHeadTokens {
				head = append(head, sqlToken{text: sb.String(), quoted: true})
			}
			continue
		}

		// Bracket-quoted identifier ([...]).
		if c == '[' {
			i++
			start := i
			for i < n && trimmed[i] != ']' {
				i++
			}
			if i >= n {
				return errors.New("unterminated bracket identifier in DDL")
			}
			ident := trimmed[start:i]
			i++
			if len(head) < maxHeadTokens {
				head = append(head, sqlToken{text: ident, quoted: true})
			}
			continue
		}

		// Unquoted identifier / keyword.
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (c >= '0' && c <= '9') {
			start := i
			for i < n {
				ch := trimmed[i]
				if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' || (ch >= '0' && ch <= '9') {
					i++
					continue
				}
				break
			}
			if len(head) < maxHeadTokens {
				head = append(head, sqlToken{text: trimmed[start:i]})
			}
			continue
		}

		// Single punctuation character (such as '(' or '.').
		if len(head) < maxHeadTokens {
			head = append(head, sqlToken{text: string(c)})
		}
		i++
	}

	if len(head) < 4 {
		return errors.New("DDL is not a valid CREATE TABLE statement")
	}
	if head[0].quoted || !strings.EqualFold(head[0].text, "CREATE") ||
		head[1].quoted || !strings.EqualFold(head[1].text, "TABLE") {
		return errors.New("DDL must begin with CREATE TABLE")
	}
	idx := 2
	if idx+2 < len(head) &&
		!head[idx].quoted && strings.EqualFold(head[idx].text, "IF") &&
		!head[idx+1].quoted && strings.EqualFold(head[idx+1].text, "NOT") &&
		!head[idx+2].quoted && strings.EqualFold(head[idx+2].text, "EXISTS") {
		idx += 3
	}
	if idx+1 >= len(head) {
		return errors.New("DDL missing table name or column definition list")
	}
	if !strings.EqualFold(head[idx].text, expectedTable) {
		return fmt.Errorf("DDL table name %q does not match expected table %q", head[idx].text, expectedTable)
	}
	if head[idx+1].quoted || head[idx+1].text != "(" {
		return fmt.Errorf("DDL table %q must be followed by column definition list '('", expectedTable)
	}
	return nil
}

func quoteSQLiteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func removeSQLiteFileAndSidecars(dstPath string) {
	_ = os.Remove(dstPath)
	_ = os.Remove(dstPath + "-journal")
	_ = os.Remove(dstPath + "-wal")
	_ = os.Remove(dstPath + "-shm")
}

func sqliteReadOnlyDSN(srcPath string) string {
	escaped := strings.NewReplacer(
		"%", "%25",
		"?", "%3F",
		"#", "%23",
	).Replace(srcPath)
	return fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)",
		escaped, sqliteSnapshotBusyTimeoutMS)
}

func sqliteWriteDSN(dstPath string) string {
	escaped := strings.NewReplacer(
		"%", "%25",
		"?", "%3F",
		"#", "%23",
	).Replace(dstPath)
	return fmt.Sprintf("file:%s?mode=rwc&_pragma=busy_timeout(%d)",
		escaped, sqliteSnapshotBusyTimeoutMS)
}
