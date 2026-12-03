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

package entc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"entgo.io/ent/dialect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ChatSearchTrigramIndexName is the PostgreSQL GIN trigram index on
// messages.msg (WHERE channel = 'web') that accelerates web chat substring
// searches of 3 or more characters (ptone/scion#7587).
const ChatSearchTrigramIndexName = "idx_messages_web_msg_trgm"

// TrigramIndexStatus describes the outcome of EnsureChatSearchTrigramIndex.
type TrigramIndexStatus string

const (
	// TrigramIndexReady means the valid trigram index was already present.
	TrigramIndexReady TrigramIndexStatus = "ready"
	// TrigramIndexCreated means the trigram index was newly created.
	TrigramIndexCreated TrigramIndexStatus = "created"
	// TrigramIndexRebuilt means an invalid index left by an interrupted
	// CONCURRENTLY build was dropped and rebuilt cleanly.
	TrigramIndexRebuilt TrigramIndexStatus = "rebuilt"
	// TrigramIndexSkippedDialect means the database is not PostgreSQL (e.g. SQLite).
	TrigramIndexSkippedDialect TrigramIndexStatus = "skipped_dialect"
	// TrigramIndexSkippedNoTable means the messages table does not exist in current_schema().
	TrigramIndexSkippedNoTable TrigramIndexStatus = "skipped_no_table"
	// TrigramIndexSkippedNoExtension means pg_trgm is not installed and could
	// not be enabled (e.g. insufficient privileges); search keeps its bounded fallback.
	TrigramIndexSkippedNoExtension TrigramIndexStatus = "skipped_no_extension"
)

// EnsureChatSearchTrigramIndex ensures the PostgreSQL pg_trgm extension is
// enabled (when permitted) and creates ChatSearchTrigramIndexName using
// CREATE INDEX CONCURRENTLY outside any transaction so live writes to messages
// are not blocked (ptone/scion#7587).
//
// Behaviour:
//   - Non-Postgres dialects (e.g. SQLite): immediate no-op returning
//     (TrigramIndexSkippedDialect, nil).
//   - Missing messages table in current_schema(): no-op returning
//     (TrigramIndexSkippedNoTable, nil).
//   - Index already exists and is valid (pg_index.indisvalid = true): no-op
//     returning (TrigramIndexReady, nil).
//   - Index exists but is invalid (indisvalid = false, left by an interrupted
//     CONCURRENTLY build): drops it with DROP INDEX CONCURRENTLY IF EXISTS and
//     rebuilds it, returning (TrigramIndexRebuilt, nil).
//   - pg_trgm is not installed and CREATE EXTENSION IF NOT EXISTS pg_trgm is
//     rejected by PostgreSQL (e.g. insufficient privileges on a restricted
//     role): logs one warning and returns (TrigramIndexSkippedNoExtension, nil)
//     so startup is never blocked and chat search keeps its bounded fallback.
func EnsureChatSearchTrigramIndex(ctx context.Context, db *sql.DB, dialectName string, logger *slog.Logger) (TrigramIndexStatus, error) {
	if !isPostgresDialect(dialectName) {
		return TrigramIndexSkippedDialect, nil
	}
	if db == nil {
		return "", errors.New("ensure chat search trigram index: db is nil")
	}
	if logger == nil {
		logger = slog.Default()
	}

	var currentSchema sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&currentSchema); err != nil {
		return "", fmt.Errorf("resolve current schema: %w", err)
	}
	if !currentSchema.Valid || currentSchema.String == "" {
		return "", errors.New("resolve current schema: current_schema() is NULL")
	}
	schemaName := currentSchema.String

	// Skip cleanly if the messages table has not been created in this schema yet.
	var hasMessages bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1
			  AND c.relname = 'messages'
			  AND c.relkind IN ('r', 'p')
		)`, schemaName).Scan(&hasMessages); err != nil {
		return "", fmt.Errorf("check messages table existence: %w", err)
	}
	if !hasMessages {
		return TrigramIndexSkippedNoTable, nil
	}

	// Fast path: check whether the index already exists and whether it is valid.
	exists, valid, err := lookupPostgresIndexState(ctx, db, schemaName, ChatSearchTrigramIndexName)
	if err != nil {
		return "", fmt.Errorf("inspect trigram index state: %w", err)
	}
	if exists && valid {
		return TrigramIndexReady, nil
	}

	// Resolve pg_trgm's schema, installing the extension if it is absent and
	// this role is permitted to do so.
	extSchema, ok, err := ensurePgTrgmExtension(ctx, db, logger)
	if err != nil {
		return "", err
	}
	if !ok {
		return TrigramIndexSkippedNoExtension, nil
	}

	rebuilt := false
	if exists && !valid {
		logger.Warn("chat search: dropping invalid trigram index from an interrupted build before rebuilding",
			"index", ChatSearchTrigramIndexName,
			"schema", schemaName,
		)
		dropStmt := fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s`,
			pgx.Identifier{schemaName, ChatSearchTrigramIndexName}.Sanitize())
		if _, err := db.ExecContext(ctx, dropStmt); err != nil {
			return "", fmt.Errorf("drop invalid trigram index %s: %w", ChatSearchTrigramIndexName, err)
		}
		rebuilt = true
	}

	// Build the partial GIN trigram index concurrently (outside a transaction)
	// so live inserts/updates on messages are not blocked. Qualify gin_trgm_ops
	// with pg_trgm's installed schema so this works even when search_path omits
	// public.
	createStmt := fmt.Sprintf(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s USING gin (msg %s.gin_trgm_ops) WHERE channel = 'web'`,
		pgx.Identifier{ChatSearchTrigramIndexName}.Sanitize(),
		pgx.Identifier{schemaName, "messages"}.Sanitize(),
		pgx.Identifier{extSchema}.Sanitize(),
	)
	if _, err := db.ExecContext(ctx, createStmt); err != nil {
		// If a concurrent replica raced and created the index, verify it is
		// valid before treating 42P07 ("relation already exists") as ready.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P07" {
			nowExists, nowValid, checkErr := lookupPostgresIndexState(ctx, db, schemaName, ChatSearchTrigramIndexName)
			if checkErr == nil && nowExists && nowValid {
				return TrigramIndexReady, nil
			}
		}
		return "", fmt.Errorf("create trigram index %s: %w", ChatSearchTrigramIndexName, err)
	}

	if rebuilt {
		return TrigramIndexRebuilt, nil
	}
	return TrigramIndexCreated, nil
}

func isPostgresDialect(dialectName string) bool {
	switch strings.ToLower(strings.TrimSpace(dialectName)) {
	case dialect.Postgres, "pgx", "postgresql":
		return true
	default:
		return false
	}
}

func lookupPostgresIndexState(ctx context.Context, db *sql.DB, schemaName, indexName string) (exists bool, valid bool, err error) {
	err = db.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = $1
		  AND c.relname = $2`, schemaName, indexName).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, valid, nil
}

func lookupPgTrgmSchema(ctx context.Context, db *sql.DB) (string, bool, error) {
	var extSchema string
	err := db.QueryRowContext(ctx, `
		SELECT n.nspname
		FROM pg_extension e
		JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = 'pg_trgm'`).Scan(&extSchema)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return extSchema, true, nil
}

func ensurePgTrgmExtension(ctx context.Context, db *sql.DB, logger *slog.Logger) (string, bool, error) {
	if extSchema, ok, err := lookupPgTrgmSchema(ctx, db); err != nil {
		return "", false, fmt.Errorf("check pg_trgm extension: %w", err)
	} else if ok {
		return extSchema, true, nil
	}

	if _, err := db.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			logger.Warn("chat search: unable to enable pg_trgm extension; falling back to bounded sequential search",
				"sqlstate", pgErr.Code,
				"error", err,
			)
			return "", false, nil
		}
		return "", false, fmt.Errorf("enable pg_trgm extension: %w", err)
	}

	extSchema, ok, err := lookupPgTrgmSchema(ctx, db)
	if err != nil {
		return "", false, fmt.Errorf("lookup pg_trgm extension schema after install: %w", err)
	}
	if !ok {
		logger.Warn("chat search: pg_trgm extension not visible after install; falling back to bounded sequential search")
		return "", false, nil
	}
	return extSchema, true, nil
}
